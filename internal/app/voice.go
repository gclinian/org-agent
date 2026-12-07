package app

import (
	"context"
	"log/slog"
	"net/url"
	"strings"

	"github.com/gclinian/org-agent/internal/config"
	"github.com/gclinian/org-agent/internal/ports"
)

// geminiHost is the host of Google's Generative Language API. Its
// OpenAI-compatible layer has no /audio/transcriptions endpoint and accepts
// audio in a chat completion only as wav or mp3; the native generateContent
// API (STT_MODE=gemini) accepts M4A, the format of LINE voice messages.
const geminiHost = "generativelanguage.googleapis.com"

// openAIOnlyHost reports whether host serves only OpenAI's API (OpenAI
// itself or an Azure OpenAI resource): it has no Google generateContent
// endpoint, so STT_MODE=gemini against it fails on every voice message.
func openAIOnlyHost(host string) bool {
	return host == "api.openai.com" || strings.HasSuffix(host, ".openai.azure.com")
}

// sttReporter is implemented by the real LLM client: it reports the
// resolved speech-to-text mode (never "auto"; "off" when STT_MODE=off or
// STT_MODEL is empty).
type sttReporter interface{ STTMode() string }

// retiredSTTModels are speech-to-text models whose provider has announced a
// shutdown date; requests fail after it.
var retiredSTTModels = map[string]string{
	"whisper-1":              "2027-02-26",
	"gpt-4o-transcribe":      "2027-02-26",
	"gpt-4o-mini-transcribe": "2027-02-26",
	"gemini-2.5-flash":       "2026-12-01",
}

// logVoiceSetup logs once at startup how voice messages will be transcribed,
// and warns about configurations under which voice messages would fail: the
// operator otherwise learns it only when the boss's first voice message is
// answered with an error notice. `org-agent preflight` proves the setup with
// a real request.
func logVoiceSetup(log *slog.Logger, cfg config.LLMConfig, model ports.LLMProvider) {
	if cfg.Provider == config.LLMMock {
		log.Info("speech-to-text: the offline mock LLM does not transcribe audio; voice messages are answered with a please-type notice",
			slog.String("stt_mode", "none"))
		return
	}
	mode := cfg.STTMode
	if r, ok := model.(sttReporter); ok {
		mode = r.STTMode()
	}
	host := sttHost(cfg)
	sttModel := strings.TrimSpace(cfg.STTModel)
	log.Info("speech-to-text configured",
		slog.String("stt_mode", mode), slog.String("stt_model", sttModel), slog.String("stt_host", host),
		slog.String("stt_language", cfg.STTLanguage))
	for _, w := range voiceSetupWarnings(cfg, mode, host) {
		log.Log(context.Background(), w.level, w.msg, w.attrs...)
	}
}

// setupWarning is one finding of voiceSetupWarnings or modelSetupWarnings.
type setupWarning struct {
	level slog.Level
	msg   string
	attrs []any
}

// sttHost is the lower-case host speech-to-text requests go to.
func sttHost(cfg config.LLMConfig) string {
	base := cfg.STTBaseURL
	if base == "" {
		base = cfg.BaseURL
	}
	return hostOf(base)
}

// hostOf returns the lower-case host of a base URL ("" when unparsable).
func hostOf(base string) string {
	if u, err := url.Parse(base); err == nil {
		return strings.ToLower(u.Hostname())
	}
	return ""
}

// IsOpenAIReasoning reports whether the chat model is an OpenAI model that
// does function calling over Chat Completions only with reasoning_effort
// "none" (the GPT-6 family). The server warns about it at startup and
// preflight checks it.
func IsOpenAIReasoning(cfg config.LLMConfig) bool {
	m := strings.ToLower(cfg.Model)
	return strings.HasPrefix(m, "gpt-6") || (hostOf(cfg.BaseURL) == "api.openai.com" && strings.HasPrefix(m, "gpt-") && !strings.HasPrefix(m, "gpt-4"))
}

// logModelSetup warns at startup about chat-model settings under which the
// agents cannot work, next to logVoiceSetup's speech-to-text findings.
func logModelSetup(log *slog.Logger, cfg config.LLMConfig) {
	for _, w := range modelSetupWarnings(cfg) {
		log.Log(context.Background(), w.level, w.msg, w.attrs...)
	}
}

// modelSetupWarnings lists what is wrong with the chat-model settings.
func modelSetupWarnings(cfg config.LLMConfig) []setupWarning {
	if cfg.Provider != config.LLMOpenAI {
		return nil
	}
	var out []setupWarning
	if IsOpenAIReasoning(cfg) && cfg.ReasoningEffort != "none" {
		out = append(out, setupWarning{slog.LevelWarn,
			"the agents will not call tools: this OpenAI model does tool calling over Chat Completions only with reasoning_effort none; set LLM_REASONING_EFFORT=none",
			[]any{slog.String("llm_model", cfg.Model), slog.String("llm_reasoning_effort", cfg.ReasoningEffort)}})
	}
	return out
}

// voiceSetupWarnings lists what is wrong or doubtful about a speech-to-text
// setup whose resolved mode is mode and whose endpoint is host.
func voiceSetupWarnings(cfg config.LLMConfig, mode, host string) []setupWarning {
	sttModel := strings.TrimSpace(cfg.STTModel)
	lower := strings.ToLower(sttModel)
	model := slog.String("stt_model", sttModel)
	var out []setupWarning
	warn := func(msg string, attrs ...any) { out = append(out, setupWarning{slog.LevelWarn, msg, attrs}) }
	info := func(msg string, attrs ...any) { out = append(out, setupWarning{slog.LevelInfo, msg, attrs}) }

	if mode == config.STTModeOff {
		if strings.EqualFold(cfg.STTMode, config.STTModeOff) {
			info("speech-to-text is off (STT_MODE=off): voice messages are answered with a please-type notice")
		} else {
			warn("voice messages cannot be transcribed: STT_MODEL is empty; senders are asked to type instead")
		}
		return out
	}
	if date, ok := retiredSTTModels[lower]; ok {
		warn("STT_MODEL is retired or scheduled for shutdown by its provider; voice messages fail after that date: switch to a current model (see .env.example)",
			model, slog.String("shutdown", date))
	}
	switch mode {
	case config.STTModeGemini:
		if strings.HasPrefix(lower, "whisper") || strings.HasPrefix(lower, "gpt-") {
			warn("voice messages will fail: STT_MODE=gemini sends the audio to Google's native API, but STT_MODEL is an OpenAI model; use a Gemini model such as gemini-3.5-flash-lite or gemini-3.5-transcribe", model)
		}
		switch {
		case openAIOnlyHost(host):
			warn("voice messages will fail: STT_MODE=gemini sends the audio to Google's native generateContent API, but the speech endpoint is OpenAI's, which has no such API; set STT_BASE_URL to Google's endpoint and STT_API_KEY to a Gemini key, or use an OpenAI speech model",
				slog.String("stt_host", host))
		case host != geminiHost:
			info("STT_MODE=gemini on a host other than Google's: this works only if it speaks Google's native generateContent API", slog.String("stt_host", host))
		}
	case config.STTModeTranscriptions:
		switch {
		case host == geminiHost:
			warn("voice messages will fail: Gemini has no /audio/transcriptions endpoint; set STT_MODE=gemini (or auto), or point STT_BASE_URL at a provider that has one",
				slog.String("stt_host", host))
		case strings.HasPrefix(lower, "gemini"):
			warn("STT_MODEL is a Gemini model but STT_MODE=transcriptions posts to /audio/transcriptions: this works only through a proxy such as LiteLLM that maps it; otherwise set STT_MODE=gemini with Google's endpoint",
				model, slog.String("stt_host", host))
		}
	case config.STTModeChat:
		switch {
		case strings.HasPrefix(lower, "whisper") || strings.Contains(lower, "transcribe"):
			warn("voice messages will fail: in STT_MODE=chat the audio goes to a chat model, but STT_MODEL is a transcription-only model", model)
		case host == geminiHost:
			warn("voice messages will likely fail: Gemini's OpenAI-compatible chat accepts audio only as wav or mp3, and LINE voice messages are M4A; set STT_MODE=gemini (or auto)",
				slog.String("stt_host", host))
		default:
			warn("STT_MODE=chat: most OpenAI-compatible chat endpoints accept audio only as wav or mp3, and LINE voice messages are M4A; run `org-agent preflight` to check that this provider accepts M4A",
				slog.String("stt_host", host))
		}
	}
	return out
}
