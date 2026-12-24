# Agent Loop Event Stream -> ACP Mapping

`internal/agent` emits a single JSON-serializable event stream consumed by the IPython-style TUI (`doro` / `internal/tui`), structured output (`doro -p --json`), host embedders (such as Dorothy), and the ACP server (`doro acp` / `internal/acp`).

## Event Mapping Table

| `doro` `agent.Event.Type` | ACP Protocol Method / Payload | Mapping Notes |
| --- | --- | --- |
| `text_delta` | `session/update` -> `sessionUpdate: "agent_message_chunk"` (`content: { type: "text", text }`) | Direct 1:1 streaming delta mapping. |
| `thinking_delta` | `session/update` -> `sessionUpdate: "agent_thought_chunk"` (`content: { type: "text", text }`) | Direct 1:1 reasoning delta mapping. |
| `tool_call_start` | `session/update` -> `sessionUpdate: "tool_call"` (`toolCallId`, `title`, `kind: "execute"`, `status: "in_progress"`, `rawInput`) | Emitted only after tool arguments are complete and JSON-validated. |
| `tool_call_result` | `session/update` -> `sessionUpdate: "tool_call_update"` (`toolCallId`, `status: "completed" \| "failed"`, `rawOutput`, `content`) | Maps execution result, `index`/`vm_generation`, preview/truncation flags, foreground logs, and structured error; `session_closed`/`session_rebuilt`/`unconfirmed` carried in `rawOutput`. |
| `permission_request` | `session/request_permission` (`toolCall`, `options: [{ optionId: "allow_once", kind: "allow_once" }, { optionId: "reject_once", kind: "reject_once" }]`) | Direct mapping. Single loop exposes only single-use (`once`) scope; no persistent grant option inside the loop. |
| `permission_reply` | Response to `session/request_permission` (`outcome: { outcome: "selected", optionId }` or `cancelled`) | Records the single-use (`scope: "once"`) decision in the unified audit/JSON stream. |
| `turn_end` | Response to `session/prompt` (`stopReason`, `_meta`) | Maps `completed` -> `end_turn`, `max_turns` -> `max_turn_requests`, `budget_exhausted` -> `max_tokens` (with `_meta` `doro_stop_reason` + `doro_error`, setting `doro_stop_reason: "context_limit_exceeded"` on `ErrContextLimitExceeded`), `canceled` -> `cancelled`, `permission_denied` -> `refusal`, `pending_verification` -> `refusal` (with `_meta` `doro_stop_reason`/`doro_error`/`doro_notice` details). Also carries `doro_usage_coverage` (`{ reported_steps, total_steps, status }`) in `_meta` when steps ran. `stream_error` maps to JSON-RPC error. |
| `background_logs` | Extension notification `_doro/event` (`{ sessionId, event }`) | Asynchronous timer logs and unhandled promise rejections buffered by `mode.Session` between turns. |
| `limit_reminder` | Extension notification `_doro/event` (`{ sessionId, event }`) | Unified convergence reminder supporting `step_limit` (replaces earlier `max_steps` wire value), `time_limit`, `token_limit`, and `context_limit` with remaining-budget fields (`remaining_steps`, `remaining_duration_ms`, `remaining_tokens`, `usage_coverage: { reported_steps, total_steps, status }`, `context_occupancy`). Multiple triggers on the same step merge into a single event (`reasons`) using the strictest policy (`final_step`/`tools_disabled`). |
| `context_pruned` | Extension notification `_doro/event` (`{ sessionId, event }`) | One-pass batch pruning of protocol-removable historical thinking blocks (`step`, `removed_blocks`, optional `estimated_tokens_before`/`after`, `source`, `confidence`). |
| `loop_guard` | Extension notification `_doro/event` (`{ sessionId, event }`) | Deterministic warn-only repetition reminder emitted once per unbroken streak (3 identical normalized code+inputs calls with unchanged results, or 3 identical error kind+message outcomes). |
| `stream_retry` | Extension notification `_doro/event` (`{ sessionId, event }`) | Bounded exponential backoff retry notification emitted after a transient upstream/transport/stream failure before re-attempting the step. When `had_partial_output: true`, any earlier `text_delta`/`thinking_delta` for that `step` was discarded from `History`/`final_text` and consumers maintaining step buffers should reset them for the retried attempt. |
| `usage` | `session/prompt` response `_meta` | Reports actual returned `model` string and nullable `*int64` token counts (missing provider metrics omitted/`null`, never zero-filled). |

## Concrete JSON Event Stream Sample (NDJSON)

The sequence below illustrates one single-tool turn with approval, background logs, usage, and completion:

```json
{"type":"thinking_delta","seq":1,"timestamp":"2026-12-23T02:40:00Z","step":1,"thinking":"Compute 6*7 in the window."}
{"type":"tool_call_start","seq":2,"timestamp":"2026-12-23T02:40:00Z","step":1,"tool_call":{"call_id":"toolu_01","tool_name":"run_code","code":"const n = 6 * 7;\nconsole.log('computed');\nn","raw_arguments":{"code":"const n = 6 * 7;\nconsole.log('computed');\nn"}}}
{"type":"permission_request","seq":3,"timestamp":"2026-12-23T02:40:00Z","step":1,"permission_request":{"request_id":"perm-1-1","call_id":"toolu_01","tool_name":"run_code","capability":"run_code","code":"const n = 6 * 7;\nconsole.log('computed');\nn"}}
{"type":"permission_reply","seq":4,"timestamp":"2026-12-23T02:40:00Z","step":1,"permission_reply":{"request_id":"perm-1-1","call_id":"toolu_01","decision":"allow","scope":"once"}}
{"type":"background_logs","seq":5,"timestamp":"2026-12-23T02:40:00Z","step":1,"background_logs":{"call_id":"toolu_01","entries":[{"level":"log","message":"timer fired"}]}}
{"type":"tool_call_result","seq":6,"timestamp":"2026-12-23T02:40:00Z","step":1,"tool_result":{"call_id":"toolu_01","tool_name":"run_code","status":"completed","has_result":true,"result":42,"logs":[{"level":"log","message":"computed"}]}}
{"type":"usage","seq":7,"timestamp":"2026-12-23T02:40:00Z","step":1,"usage":{"model":"claude-sonnet-4-5-20250929","usage":{"input_tokens":120,"output_tokens":35}}}
{"type":"text_delta","seq":8,"timestamp":"2026-12-23T02:40:01Z","step":2,"text":"The result is 42."}
{"type":"usage","seq":9,"timestamp":"2026-12-23T02:40:01Z","step":2,"usage":{"model":"claude-sonnet-4-5-20250929","usage":{"input_tokens":180,"output_tokens":8}}}
{"type":"turn_end","seq":10,"timestamp":"2026-12-23T02:40:01Z","step":2,"turn_end":{"stop_reason":"completed","final_text":"The result is 42.","model":"claude-sonnet-4-5-20250929","steps":2,"tool_calls":1,"usage":{"input_tokens":300,"output_tokens":43}}}
```
