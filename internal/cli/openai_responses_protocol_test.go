package cli

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/llm"
)

func TestCLI_OpenAIResponsesProtocolRoutingAndEndToEnd(t *testing.T) {
	// 1. --help lists openai-responses.
	appHelp, outHelp, _ := newTestApp("", emptyEnv)
	if code := appHelp.Run([]string{"--help"}); code != ExitOK {
		t.Fatalf("--help exit = %d, want 0", code)
	}
	if !strings.Contains(outHelp.String(), "openai-responses") {
		t.Fatalf("--help output missing openai-responses: %s", outHelp.String())
	}

	// 2. ResolveModelConfigWithOptions defaults BaseURL to https://api.openai.com/v1
	// and falls back to OPENAI_API_KEY / OPENAI_MODEL when --protocol openai-responses is used.
	env := map[string]string{
		"OPENAI_API_KEY": "sk-test-responses-cli",
		"OPENAI_MODEL":   "gpt-5",
	}
	mc, err := ResolveModelConfigWithOptions(ModelConfigOptions{
		Protocol: "openai-responses",
		Getenv:   func(k string) string { return env[k] },
	})
	if err != nil {
		t.Fatalf("ResolveModelConfigWithOptions(openai-responses): %v", err)
	}
	llmCfg := mc.ToLLMConfig()
	if llmCfg.ResolvedProtocol() != llm.ProtocolOpenAIResponses || llmCfg.BaseURL != "https://api.openai.com/v1" || llmCfg.Model != "gpt-5" {
		t.Fatalf("unexpected ToLLMConfig: %+v", llmCfg)
	}

	// 3. End-to-end doro -p with --protocol openai-responses against local mock /v1/responses server:
	// Turn 1 invokes run_code with encrypted reasoning; Turn 2 replays encrypted_content + function_call_output.
	const encToken = "enc_cli_e2e_reasoning_token"
	handler := llm.NewMockHandler(
		llm.MockStep{
			Chunks: []llm.MockChunk{
				{Event: "response.created", Data: `{"type":"response.created","response":{"id":"resp_cli_1","model":"gpt-5","status":"in_progress"}}`},
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_cli_1","type":"reasoning","status":"in_progress","summary":[]}}`},
				{Event: "response.reasoning_summary_text.delta", Data: `{"type":"response.reasoning_summary_text.delta","item_id":"rs_cli_1","output_index":0,"summary_index":0,"delta":"Calculate 21*2."}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_cli_1","type":"reasoning","status":"completed","summary":[{"type":"summary_text","text":"Calculate 21*2."}],"encrypted_content":"` + encToken + `"}}`},
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_cli_1","type":"function_call","status":"in_progress","call_id":"call_cli_1","name":"run_code","arguments":""}}`},
				{Event: "response.function_call_arguments.delta", Data: `{"type":"response.function_call_arguments.delta","item_id":"fc_cli_1","output_index":1,"delta":"{\"code\":\"21 * 2\"}"}`},
				{Event: "response.function_call_arguments.done", Data: `{"type":"response.function_call_arguments.done","item_id":"fc_cli_1","output_index":1,"arguments":"{\"code\":\"21 * 2\"}"}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":1,"item":{"id":"fc_cli_1","type":"function_call","status":"completed","call_id":"call_cli_1","name":"run_code","arguments":"{\"code\":\"21 * 2\"}"}}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_cli_1","model":"gpt-5","status":"completed","usage":{"input_tokens":80,"output_tokens":30,"output_tokens_details":{"reasoning_tokens":18},"total_tokens":110}}}`},
			},
		},
		llm.MockStep{
			Chunks: []llm.MockChunk{
				{Event: "response.created", Data: `{"type":"response.created","response":{"id":"resp_cli_2","model":"gpt-5","status":"in_progress"}}`},
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_cli_2","type":"message","role":"assistant","status":"in_progress","content":[]}}`},
				{Event: "response.output_text.delta", Data: `{"type":"response.output_text.delta","item_id":"msg_cli_2","output_index":0,"content_index":0,"delta":"Result is 42."}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_cli_2","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Result is 42."}]}}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_cli_2","model":"gpt-5","status":"completed","usage":{"input_tokens":140,"input_tokens_details":{"cached_tokens":60},"output_tokens":10,"total_tokens":150}}}`},
			},
		},
	)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	e2eEnv := map[string]string{
		"DORO_API_KEY": "sk-cli-e2e-key",
	}
	app, outBuf, errBuf := newTestApp("", func(k string) string { return e2eEnv[k] })
	code := app.Run([]string{
		"-p", "compute 21*2",
		"--protocol", "openai-responses",
		"--base-url", srv.URL,
		"--model", "gpt-5",
		"--effort", "low",
		"--trust-mode",
	})
	if code != ExitOK {
		t.Fatalf("doro -p --protocol openai-responses exit = %d, stderr = %q", code, errBuf.String())
	}
	if !strings.Contains(outBuf.String(), "Result is 42.") {
		t.Fatalf("unexpected stdout: %q", outBuf.String())
	}
	if strings.Contains(outBuf.String(), encToken) || strings.Contains(errBuf.String(), encToken) {
		t.Fatalf("encrypted_content leaked to CLI output")
	}

	recs := handler.Recorded()
	if len(recs) != 2 {
		t.Fatalf("expected 2 requests to /v1/responses, got %d", len(recs))
	}
	if recs[0].Path != "/v1/responses" || recs[1].Path != "/v1/responses" {
		t.Fatalf("unexpected paths: %q, %q", recs[0].Path, recs[1].Path)
	}
	if !strings.Contains(string(recs[1].Body), encToken) ||
		!strings.Contains(string(recs[1].Body), `"fc_cli_1"`) ||
		!strings.Contains(string(recs[1].Body), `"call_cli_1"`) ||
		!strings.Contains(string(recs[1].Body), `"function_call_output"`) {
		t.Fatalf("Turn 2 payload missing replayed encrypted reasoning or correlated tool output: %s", recs[1].Body)
	}
}
