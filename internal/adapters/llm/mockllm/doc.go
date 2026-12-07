// Package mockllm provides two implementations of ports.LLMProvider that
// need no API key and no network:
//
//   - Scripted replays a queue of canned steps and records every request. It
//     is meant for unit tests of agents.
//   - Brain is a deterministic, rule-based fake model that understands the
//     prompt protocol of internal/ports (dispatch_task, submit_draft and the
//     tagged blocks of the system prompts) well enough to run the whole
//     product demo offline. The application selects it with LLM_PROVIDER=mock.
//
// The package also exports ParseTimeExpression, the Traditional Chinese
// date/time-of-day parser that Brain uses to turn phrases such as
// 「下週三下午」 or 「明天下午3點」 into calendar search parameters.
package mockllm
