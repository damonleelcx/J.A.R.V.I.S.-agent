package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/damonleelcx/J.A.R.V.I.S.-agent/internal/platform/errs"
	"github.com/damonleelcx/J.A.R.V.I.S.-agent/internal/platform/logx"
)

// Speech to text, for the shared session's transcript (PRD AUD-03, COL-01).
//
// # Where this runs
//
// Not at /audio/transcriptions. The OpenAI-compatible surface this provider
// exposes does not implement that route — it returns 404 — and transcription is
// reached through the ordinary chat endpoint with an `input_audio` content part.
// Measured, not assumed: `docs/spikes/2026-09-03-webrtc-sfu/`.
//
// One model does not take that path. Token Plan lists qwen-audio-3.0-asr-flash
// and answers chat/completions for it with HTTP 400 and an empty object;
// qwen3-asr-flash is 404 there. The transcript comes back from the DashScope
// generation API on the same host. See transcribeGeneration.
//
// # The system context is a CORRECTNESS requirement, not a tuning parameter
//
// This is the finding that shapes this file. With no system context, the model
// drops decimal points out of realistic engineering speech:
//
//	spoken:   "wall thickness to two point five millimetres, tolerance ± zero point one"
//	returned: "wall thickness to two five millimeters tolerance plus or minus zero one"
//
// Reproducibly, 5 runs of 5. A 2.5 mm wall becomes "two five". In an engineering
// transcript that is not a transcription artefact — it is a wrong number that
// reads like a right one, arriving through a path RSN-06's "no fabricated
// measurements" rule does not currently watch.
//
// Two things were established by controlled experiment and both are encoded
// below:
//
//   - **Domain vocabulary alone does not fix it.** It corrects identifiers
//     ("AK73" rather than "AK seven three") and still drops the decimal on
//     shorter utterances, 5 of 5. AUD-03 lists vocabulary and unit-aware
//     transcription as separate capabilities; this is why.
//   - **An explicit decimal rule is the lever that worked in every case.**
//
// The failure is also shaped to survive a careless test: a bare "zero point
// five" transcribes correctly with no context at all, and the corruption appears
// only inside realistic sentences. Anything that changes `asrContext` must be
// re-checked against real speech — `make test-asr` is the fence.
const asrContext = "Engineering design review. Transcribe exactly what is said. " +
	"Vocabulary: bracket, fillet, chamfer, tolerance, wall thickness, bore, flange, " +
	"millimetres, microns, newton metres, datum, fixture, assembly, revision. " +
	"Write spoken decimals with the word point preserved: 'two point five' must be " +
	"written as 'two point five' and must not become 'two five'. Preserve units, " +
	"tolerances and part identifiers exactly as spoken. Return only the transcript."

// maxAudioBytes bounds one transcription request.
//
// The audio is base64'd into a JSON body, so the request is roughly a third
// larger again. A segment this size is already far longer than any utterance the
// segmenter should produce; reaching it means segmentation is broken, and
// failing loudly here is better than a multi-megabyte request that times out.
const maxAudioBytes = 8 << 20

// Transcript is what one segment of audio was heard to say.
type Transcript struct {
	Text string
	// Model is which model produced it, for the timeline and for cost review.
	Model string
	// AudioTokens is what the provider billed for the audio, when it says.
	AudioTokens int64
	// Unanswered is true when the provider answered 200 with no choices at all.
	//
	// The media plane treats that as an empty segment and must go on doing so
	// (see the warning below). The workbench cannot: a person who held the
	// button and spoke is not a quiet room, and "nothing was heard" would be a
	// false account of a model that never answered. Measured 2026-09-15:
	// qwen-audio-3.0-realtime-plus answers every input_audio request this way.
	Unanswered bool
}

// Transcribe converts one segment of audio to text.
//
// mimeType is the container, e.g. "audio/ogg" for the Ogg Opus the media plane
// produces. It is passed through to the data URI rather than sniffed, because
// the caller packaged the bytes and knows what they are.
//
// An empty transcript is returned as an empty Transcript and no error: silence,
// a cough, and a segment of comfort noise are ordinary, and a room where every
// pause produced an error in the log would train everybody to ignore the log.
func (c *OpenAICompatible) Transcribe(ctx context.Context, audio []byte, mimeType string) (*Transcript, error) {
	const op = "llm.Transcribe"

	if len(audio) == 0 {
		return &Transcript{}, nil
	}
	if len(audio) > maxAudioBytes {
		return nil, errs.New(op, errs.CodePayloadTooLarge).
			WithDetail("an audio segment of %d bytes exceeds the %d byte limit; segmentation is producing segments far longer than an utterance",
				len(audio), maxAudioBytes)
	}
	model := c.models[RoleTranscriber]
	if model == "" {
		return nil, errs.New(op, errs.CodeConfigInvalid).
			WithDetail("no transcription model is configured; set FORGE_LLM_TRANSCRIBER_MODEL")
	}

	endpoint := c.transcriberURL + "/chat/completions"
	var body []byte
	var err error
	if tokenPlanASR(model) {
		// This model is not on /chat/completions. The generation API is on the
		// same host, and it is the call that returns a transcript.
		endpoint = c.generationEndpoint()
		body, err = generationBody(model, audio, mimeType)
	} else {
		body, err = json.Marshal(map[string]any{
			"model": model,
			"messages": []any{
				map[string]any{"role": "system",
					"content": []any{map[string]any{"type": "text", "text": asrContext}}},
				map[string]any{"role": "user",
					"content": []any{map[string]any{
						"type": "input_audio",
						"input_audio": map[string]any{
							"data": "data:" + mimeType + ";base64," +
								base64.StdEncoding.EncodeToString(audio),
						},
					}}},
			},
		})
	}
	if err != nil {
		return nil, errs.Wrap(op, errs.CodeSerializationFail, err)
	}

	// The transcriber's own endpoint and key when FORGE_LLM_TRANSCRIBER_BASE_URL
	// is set, otherwise the chat endpoint's — resolved once at construction by
	// config.LLMConfig.TranscriberEndpoint. Same http.Client, so the same
	// FORGE_LLM_REQUEST_TIMEOUT, and still no retry loop: a room re-segments
	// and a person holds the button again, and either is cheaper than a stale
	// transcript arriving late.
	//
	// ‼️ c.baseURL and c.apiKey must not appear in this function. The production
	// chat endpoint serves no speech model, and its key must never reach the host
	// that does.
	// The general request timeout, for a caller that set no deadline. It used to
	// arrive as http.Client.Timeout; see requestTimeout in openai_compatible.go.
	ctx, cancelBound := c.boundAttempt(ctx)
	defer cancelBound()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errs.Wrap(op, errs.CodeInternal, err)
	}
	if c.transcriberKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.transcriberKey)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		up := newUpstream(0, nil, err, c.secrets()...)
		return nil, up.annotate(errs.Wrap(op, errs.CodeExternalUnavailable, up).
			WithDetail("the transcription request did not complete: %s", up.Transport))
	}
	defer func() { _ = resp.Body.Close() }()

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Output *struct {
			Text string `json:"text"`
		} `json:"output"`
		Text  *string `json:"text"`
		Usage struct {
			PromptTokensDetails struct {
				AudioTokens int64 `json:"audio_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
		Error *struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	raw := new(bytes.Buffer)
	if _, err := raw.ReadFrom(resp.Body); err != nil {
		up := newUpstream(resp.StatusCode, nil, err, c.secrets()...)
		return nil, up.annotate(errs.Wrap(op, errs.CodeExternalUnavailable, up).
			WithDetail("%s", up.Sentence()))
	}
	if resp.StatusCode >= 400 {
		// A 404 here means the ASR model was retired, not that the provider is
		// down — so it names what the endpoint DOES serve, through the same
		// helper the chat path uses. Measured 2026-09-06: this provider retired
		// the models behind all three roles at once, and this surface said only
		// "Model not exist."
		//
		// ‼️ And a 404 is CONNECTOR_UNAVAILABLE, not EXTERNAL_UNAVAILABLE.
		//
		// An outage is a 503, and a 503's detail is withheld from the HTTP
		// response — so the workbench microphone told its user "an external
		// service could not be reached" while the log held the one sentence that
		// fixes it. Nothing is down: the endpoint is up and says it does not serve
		// this model. Measured 2026-09-15 on the production endpoint, which
		// serves no speech-to-text model at all. The media plane logs either code
		// the same way, so rooms are unaffected.
		code := errs.CodeExternalUnavailable
		if resp.StatusCode == http.StatusNotFound {
			code = errs.CodeConnectorUnavailable
			// The cached "served" answer is now contradicted by the endpoint
			// itself, so the next page asks again rather than advertising a
			// model that just answered 404 (see transcriber_served.go).
			c.forgetTranscriberAnswer()
		}
		up := newUpstream(resp.StatusCode, raw.Bytes(), nil, c.secrets()...)
		return nil, up.annotate(errs.Wrap(op, code, up).
			WithDetail("the transcription provider at %s says %s%s",
				c.transcriberURL, up.Sentence(),
				c.whatIsServed(ctx, resp.StatusCode, RoleTranscriber)))
	}
	if err := json.Unmarshal(raw.Bytes(), &parsed); err != nil {
		return nil, errs.Wrap(op, errs.CodeSerializationFail, err).
			WithDetail("the transcription response was not JSON: %s", truncate(raw.String(), 300))
	}
	if parsed.Error != nil {
		// A 200 carrying an error object. Kept through the one door rather than
		// interpolated from the decoded body: this message is on its way to a
		// log and to the workbench, and a provider that quotes the request it
		// rejected would otherwise put our key on both.
		up := newUpstream(resp.StatusCode, raw.Bytes(), nil, c.secrets()...)
		return nil, up.annotate(errs.Wrap(op, errs.CodeExternalUnavailable, up).
			WithDetail("the transcription provider refused: %s", up.Sentence()))
	}
	text, heard := transcriptText(parsed)
	if !heard {
		// HTTP 200 with no transcript is the shape a silently-changed wire format
		// takes. Warned rather than returned as empty, because "everybody has
		// stopped talking" and "the response no longer parses" must not look the
		// same in the transcript.
		c.log.Warn(ctx, logx.EventASREmptyResponse,
			"model", model, "bytes", len(audio), "body", truncate(raw.String(), 200))
		// Text stays empty so the media plane is unchanged; Unanswered is what
		// lets the workbench refuse to call it silence.
		return &Transcript{Model: model, Unanswered: true}, nil
	}

	return &Transcript{
		Text:        strings.TrimSpace(text),
		Model:       model,
		AudioTokens: parsed.Usage.PromptTokensDetails.AudioTokens,
	}, nil
}

// tokenPlanASR is the speech model a Token Plan key can actually call.
//
// Measured 2026-11-30 with that key against token-plan.cn-beijing.maas.aliyuncs.com:
// GET /compatible-mode/v1/models lists qwen-audio-3.0-asr-flash (and not
// qwen3-asr-flash). POST /compatible-mode/v1/chat/completions returns 400 {}
// for it. POST /api/v1/services/aigc/multimodal-generation/generation returns
// the transcript for Ogg, WebM and MP4, which is what browsers record.
// DashScope's compatible-mode host rejects the Token Plan key with 401, so
// pointing FORGE_LLM_TRANSCRIBER_BASE_URL at it does not help.
func tokenPlanASR(model string) bool {
	return model == "qwen-audio-3.0-asr-flash"
}

// generationEndpoint is the DashScope speech API on the transcriber's host.
//
// The configured base URL stays the compatible-mode root, because that is
// where GET /models lives and where the "is this model served" check looks.
// The speech call is a different path on the same host.
func (c *OpenAICompatible) generationEndpoint() string {
	u, err := url.Parse(c.transcriberURL)
	if err != nil || u.Host == "" {
		return strings.TrimRight(c.transcriberURL, "/") +
			"/api/v1/services/aigc/multimodal-generation/generation"
	}
	u.Path = "/api/v1/services/aigc/multimodal-generation/generation"
	u.RawQuery, u.Fragment = "", ""
	return u.String()
}

// generationBody is the Token Plan speech request.
//
// No system message. On qwen3-asr the context below is what stops "two point
// five" becoming "two five". On this model the same text does the opposite:
// measured on the engineering fixture, with no system message the transcript
// is "two point five" and "zero point one"; with asrContext it is "2.5" and
// "0.1". parameters.format is required. The data URI uses the container, not
// a codec parameter — "audio/webm;codecs=opus" is not a data-URI media type.
func generationBody(model string, audio []byte, mimeType string) ([]byte, error) {
	mimeType = bareAudioMIME(mimeType)
	return json.Marshal(map[string]any{
		"model": model,
		"input": map[string]any{
			"messages": []any{
				map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "input_audio", "input_audio": map[string]any{
						"data": "data:" + mimeType + ";base64," +
							base64.StdEncoding.EncodeToString(audio),
					}},
				}},
			},
		},
		"parameters": map[string]any{"format": audioFormat(mimeType)},
	})
}

func bareAudioMIME(mimeType string) string {
	mt := mimeType
	if i := strings.Index(mt, ";"); i >= 0 {
		mt = mt[:i]
	}
	mt = strings.ToLower(strings.TrimSpace(mt))
	if mt == "" {
		return "audio/wav"
	}
	return mt
}

// audioFormat is parameters.format for the generation API. mp3 is the name
// that API uses for audio/mpeg; the others are the subtype, and each of ogg,
// webm and mp4 was transcribed from the committed fixtures.
func audioFormat(mimeType string) string {
	switch bareAudioMIME(mimeType) {
	case "audio/mpeg", "audio/mp3":
		return "mp3"
	case "audio/wav", "audio/x-wav", "audio/wave":
		return "wav"
	default:
		_, sub, ok := strings.Cut(bareAudioMIME(mimeType), "/")
		if ok && sub != "" {
			return sub
		}
		return "wav"
	}
}

// transcriptText is the words in either wire format.
//
// Chat completions put them in choices[0].message.content. The generation API
// puts them in output.text (and again at the top level). An empty string is a
// transcript of silence. A body with neither field answered without
// transcribing — the 200 {"status_message":"Success."} this provider returns
// for a realtime model that was asked over REST.
func transcriptText(parsed struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Output *struct {
		Text string `json:"text"`
	} `json:"output"`
	Text  *string `json:"text"`
	Usage struct {
		PromptTokensDetails struct {
			AudioTokens int64 `json:"audio_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	} `json:"error"`
}) (string, bool) {
	switch {
	case parsed.Output != nil:
		return parsed.Output.Text, true
	case parsed.Text != nil:
		return *parsed.Text, true
	case len(parsed.Choices) > 0:
		return parsed.Choices[0].Message.Content, true
	default:
		return "", false
	}
}

// TranscriberModel reports which model transcribes, for logs and the timeline.
func (c *OpenAICompatible) TranscriberModel() string { return c.models[RoleTranscriber] }
