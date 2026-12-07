package llm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/gclinian/org-agent/internal/ports"
)

// ---- Gemini native speech-to-text -------------------------------------------
//
// STTModeGemini posts to {root}/models/{model}:generateContent with the
// audio as an inline_data part. Request:
//
//	{"contents":[{"role":"user","parts":[
//	    {"text":"<instruction>"},
//	    {"inline_data":{"mime_type":"audio/m4a","data":"<base64>"}}]}],
//	 "generationConfig":{"temperature":0}}
//
// A dedicated transcription model (gemini-3.5-transcribe) is sent the audio
// part alone, as Google documents it, plus the optional language hint:
//
//	{"contents":[{"role":"user","parts":[{"inline_data":{...}}]}],
//	 "generationConfig":{"audioTranscriptionConfig":{"languageCodes":["zh-TW"]}}}
//
// It takes no instruction, so the STT prompt is not sent. It answers in
// parts[].audioTranscription.text instead of parts[].text.

type geminiRequestWire struct {
	Contents         []geminiContentWire `json:"contents"`
	GenerationConfig *geminiGenConfig    `json:"generationConfig,omitempty"`
}

type geminiContentWire struct {
	Role  string           `json:"role"`
	Parts []geminiPartWire `json:"parts"`
}

type geminiPartWire struct {
	Text       string            `json:"text,omitempty"`
	InlineData *geminiInlineData `json:"inline_data,omitempty"`
}

type geminiInlineData struct {
	MimeType string `json:"mime_type"`
	Data     string `json:"data"`
}

type geminiGenConfig struct {
	Temperature              *float64                  `json:"temperature,omitempty"`
	AudioTranscriptionConfig *geminiAudioTranscription `json:"audioTranscriptionConfig,omitempty"`
}

type geminiAudioTranscription struct {
	LanguageCodes []string `json:"languageCodes"`
}

// geminiLanguageCode turns the speech-to-text language hint into the BCP-47
// code a dedicated transcription model takes. A bare "zh" becomes "zh-TW":
// this product's users write Traditional Chinese (Taiwan), and a bare "zh"
// leaves the writing system to the model. A code that already names a region
// or script ("zh-TW", "zh-Hant", "en-US") and any other bare code ("en") are
// passed as they are; "_" is accepted in place of "-".
func geminiLanguageCode(lang string) string {
	lang = strings.ReplaceAll(strings.TrimSpace(lang), "_", "-")
	if strings.EqualFold(lang, "zh") {
		return "zh-TW"
	}
	return lang
}

// isGeminiTranscriptionModel reports whether model is a dedicated
// speech-to-text model, which takes the audio without an instruction.
func isGeminiTranscriptionModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "transcribe")
}

// buildGeminiTranscribeBody renders the generateContent request, with the
// audio base64-encoded straight into the body.
func (c *Client) buildGeminiTranscribeBody(req ports.TranscribeRequest) ([]byte, int64, error) {
	audio := geminiPartWire{InlineData: &geminiInlineData{MimeType: geminiAudioMIME(req), Data: audioDataMarker}}
	envelope := geminiRequestWire{Contents: []geminiContentWire{{Role: "user"}}}
	if isGeminiTranscriptionModel(c.sttModel) {
		envelope.Contents[0].Parts = []geminiPartWire{audio}
		if code := geminiLanguageCode(req.Language); code != "" {
			envelope.GenerationConfig = &geminiGenConfig{
				AudioTranscriptionConfig: &geminiAudioTranscription{LanguageCodes: []string{code}},
			}
		}
		if strings.TrimSpace(req.Prompt) != "" {
			c.promptUnusedOnce.Do(func() {
				c.log.Info("the speech-to-text prompt (STT_PROMPT) is not used by a dedicated transcription model; only the language hint (STT_LANGUAGE) is sent",
					slog.String("model", c.sttModel))
			})
		}
	} else {
		zero := 0.0
		envelope.Contents[0].Parts = []geminiPartWire{{Text: transcriptionInstruction(req)}, audio}
		envelope.GenerationConfig = &geminiGenConfig{Temperature: &zero}
	}
	return encodeWithAudio(envelope, req.Audio)
}

// geminiMIMETypes maps audioFormat's names onto the audio MIME types the
// native API lists (audio/wav, audio/mp3, audio/aiff, audio/aac, audio/ogg,
// audio/flac, audio/m4a, audio/opus, audio/webm, …). audio/mp4 and
// audio/x-m4a are not on that list, so M4A is always declared audio/m4a.
var geminiMIMETypes = map[string]string{
	"m4a":  "audio/m4a",
	"mp3":  "audio/mp3",
	"wav":  "audio/wav",
	"aac":  "audio/aac",
	"ogg":  "audio/ogg",
	"flac": "audio/flac",
	"opus": "audio/opus",
	"aiff": "audio/aiff",
	"webm": "audio/webm",
}

// geminiAudioMIME is the documented MIME type for the clip: from the
// request's content type or file extension, else audio/m4a (LINE voice).
func geminiAudioMIME(req ports.TranscribeRequest) string {
	if t, ok := geminiMIMETypes[audioFormat(req)]; ok {
		return t
	}
	return "audio/m4a"
}

// geminiResponseWire is the part of a generateContent response the
// transcript is read from. Both spellings of the snake/camel-cased fields
// are accepted.
type geminiResponseWire struct {
	Candidates []struct {
		Content *struct {
			Parts []geminiResponsePart `json:"parts"`
		} `json:"content"`
		FinishReason      string `json:"finishReason"`
		FinishReasonSnake string `json:"finish_reason"`
	} `json:"candidates"`
	PromptFeedback      *geminiPromptFeedback `json:"promptFeedback"`
	PromptFeedbackSnake *geminiPromptFeedback `json:"prompt_feedback"`
}

type geminiPromptFeedback struct {
	BlockReason      string `json:"blockReason"`
	BlockReasonSnake string `json:"block_reason"`
}

type geminiResponsePart struct {
	Text                    *string            `json:"text"`
	Thought                 bool               `json:"thought"`
	AudioTranscription      *geminiTranscribed `json:"audioTranscription"`
	AudioTranscriptionSnake *geminiTranscribed `json:"audio_transcription"`
}

type geminiTranscribed struct {
	Text string `json:"text"`
}

// parseGeminiTranscription returns the transcript of the first candidate:
// its text parts (thoughts skipped) and audio transcriptions, concatenated
// and trimmed. A blocked prompt and a Google error envelope are errors.
func parseGeminiTranscription(resp *response) (string, error) {
	trimmed := bytes.TrimSpace(resp.body)
	if _, _, _, ok := parseErrorEnvelope(trimmed); ok {
		return "", newAPIError(resp.status, resp.body)
	}
	var out geminiResponseWire
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return "", fmt.Errorf("llm: transcribe: decode response: %w", err)
	}
	if len(out.Candidates) == 0 {
		if reason := out.blockReason(); reason != "" {
			return "", fmt.Errorf("llm: transcribe: the provider blocked the request (blockReason %s)", reason)
		}
		return "", errors.New("llm: transcribe: response has no candidates")
	}
	cand := out.Candidates[0]
	var b strings.Builder
	if cand.Content != nil {
		for _, p := range cand.Content.Parts {
			if p.Text != nil && !p.Thought {
				b.WriteString(*p.Text)
			}
			for _, at := range []*geminiTranscribed{p.AudioTranscription, p.AudioTranscriptionSnake} {
				if at != nil {
					b.WriteString(at.Text)
				}
			}
		}
	}
	text := strings.TrimSpace(b.String())
	reason := cand.FinishReason
	if reason == "" {
		reason = cand.FinishReasonSnake
	}
	if text == "" && reason != "" && reason != "STOP" {
		return "", fmt.Errorf("llm: transcribe: no transcript (finishReason %s)", reason)
	}
	return text, nil
}

func (r geminiResponseWire) blockReason() string {
	for _, pf := range []*geminiPromptFeedback{r.PromptFeedback, r.PromptFeedbackSnake} {
		if pf == nil {
			continue
		}
		if pf.BlockReason != "" {
			return pf.BlockReason
		}
		if pf.BlockReasonSnake != "" {
			return pf.BlockReasonSnake
		}
	}
	return ""
}
