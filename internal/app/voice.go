package app

import (
	"log/slog"
	"net/url"
	"strings"

	"github.com/gclinian/org-agent/internal/config"
	"github.com/gclinian/org-agent/internal/ports"
)

// geminiHost is the host of Gemini's OpenAI-compatible API. Its
// documentation (https://aistudio.google.com/docs/openai) shows audio only
// as an input_audio part of a chat completion and lists no
// /audio/transcriptions endpoint.
const geminiHost = "generativelanguage.googleapis.com"

// sttModeReporter is implemented by the real LLM client: it reports the
// resolved speech-to-text mode (never "auto").
type sttModeReporter interface{ STTMode() string }

// logVoiceSetup logs once at startup how voice messages will be transcribed,
// and warns about configurations under which every voice message would fail:
// the operator otherwise learns it only when the boss's first voice message
// is answered with an error notice.
func logVoiceSetup(log *slog.Logger, cfg config.LLMConfig, model ports.LLMProvider) {
	if cfg.Provider == config.LLMMock {
		log.Info("speech-to-text: the offline mock LLM does not transcribe audio; voice messages are answered with a please-type notice",
			slog.String("stt_mode", "none"))
		return
	}
	mode := cfg.STTMode
	if r, ok := model.(sttModeReporter); ok {
		mode = r.STTMode()
	}
	base := cfg.STTBaseURL
	if base == "" {
		base = cfg.BaseURL
	}
	host := ""
	if u, err := url.Parse(base); err == nil {
		host = strings.ToLower(u.Hostname())
	}
	sttModel := strings.TrimSpace(cfg.STTModel)
	log.Info("speech-to-text configured",
		slog.String("stt_mode", mode), slog.String("stt_model", sttModel), slog.String("stt_host", host),
		slog.String("stt_language", cfg.STTLanguage))

	switch {
	case sttModel == "":
		log.Warn("voice messages cannot be transcribed: STT_MODEL is empty; senders are asked to type instead")
	case mode == config.STTModeChat && strings.HasPrefix(strings.ToLower(sttModel), "whisper"):
		log.Warn("voice messages will fail: in STT_MODE=chat the audio goes to a chat model, but STT_MODEL is a transcription-only model; set STT_MODEL to an audio-capable chat model such as gemini-2.5-flash",
			slog.String("stt_model", sttModel))
	case mode == config.STTModeTranscriptions && host == geminiHost:
		log.Warn("voice messages will fail: Gemini's OpenAI-compatible API has no /audio/transcriptions endpoint; set STT_MODE=chat (or auto), or point STT_BASE_URL at a provider that has one",
			slog.String("stt_host", host))
	}
}
