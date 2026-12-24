package llm

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestCompileOutputSchemaStartupValidation(t *testing.T) {
	t.Run("valid draft 2020-12 with internal $ref and strict compatibility", func(t *testing.T) {
		strictRaw := `{
			"$schema": "https://json-schema.org/draft/2020-12/schema",
			"title": "Review Report",
			"description": "Structured review summary",
			"type": "object",
			"properties": {
				"status": {"type": "string", "enum": ["pass", "fail"]},
				"item": {"$ref": "#/$defs/Item"}
			},
			"required": ["status", "item"],
			"additionalProperties": false,
			"$defs": {
				"Item": {
					"type": "object",
					"properties": {
						"name": {"type": "string"}
					},
					"required": ["name"],
					"additionalProperties": false
				}
			}
		}`
		s, err := CompileOutputSchema("report.schema", []byte(strictRaw))
		if err != nil {
			t.Fatalf("CompileOutputSchema valid strict: %v", err)
		}
		if !s.IsStrictNativeCompatible() {
			t.Fatalf("expected strict-compatible schema")
		}
		if s.WireName() != "report_schema" {
			t.Fatalf("WireName() = %q, want report_schema", s.WireName())
		}
		if err := s.ValidateJSON(`{"status":"pass","item":{"name":"ok"}}`); err != nil {
			t.Fatalf("ValidateJSON valid instance: %v", err)
		}
		if err := s.ValidateJSON(`{"status":"unknown","item":{"name":"ok"}}`); err == nil {
			t.Fatalf("expected enum validation error")
		}
		if err := s.ValidateJSON(`{"status":"pass","item":{"name":"ok","extra":1}}`); err == nil {
			t.Fatalf("expected additionalProperties validation error")
		}
	})

	t.Run("valid draft-07 with numeric bounds and pattern (non-strict native)", func(t *testing.T) {
		raw := `{
			"$schema": "http://json-schema.org/draft-07/schema#",
			"type": "object",
			"properties": {
				"score": {"type": "integer", "minimum": 0, "maximum": 100},
				"tag": {"type": "string", "pattern": "^[a-z]+$"}
			},
			"required": ["score"]
		}`
		s, err := CompileOutputSchema("", []byte(raw))
		if err != nil {
			t.Fatalf("CompileOutputSchema draft-07: %v", err)
		}
		if s.IsStrictNativeCompatible() {
			t.Fatalf("expected schema with minimum/pattern/optional field to be non-strict native")
		}
		if err := s.ValidateJSON(`{"score":95,"tag":"alpha"}`); err != nil {
			t.Fatalf("ValidateJSON valid draft-07: %v", err)
		}
		if err := s.ValidateJSON(`{"score":101}`); err == nil {
			t.Fatalf("expected maximum error")
		}
		if err := s.ValidateJSON(`{"score":50,"tag":"BAD_1"}`); err == nil {
			t.Fatalf("expected pattern error")
		}
	})

	t.Run("rejects prose, markdown fences, trailing tokens, and empty output", func(t *testing.T) {
		s, err := CompileOutputSchema("simple", []byte(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`))
		if err != nil {
			t.Fatalf("CompileOutputSchema: %v", err)
		}
		for _, bad := range []string{
			"",
			"   \n\t ",
			"```json\n{\"ok\":true}\n```",
			"Here is the answer: {\"ok\":true}",
			"{\"ok\":true} done",
			"{\"ok\":true}{\"ok\":true}",
			"{\"ok\":\"yes\"}",
			string([]byte{0xff, 0xfe}),
		} {
			if err := s.ValidateJSON(bad); err == nil {
				t.Errorf("ValidateJSON(%q) succeeded, want error", bad)
			}
		}
	})

	t.Run("rejects invalid schemas, unsupported dialects, unsupported keywords, and external $ref", func(t *testing.T) {
		cases := []struct {
			name    string
			raw     []byte
			wantSub string
		}{
			{"empty", []byte(""), "empty"},
			{"invalid utf-8", []byte{0xff, 0xfe}, "UTF-8"},
			{"boolean schema", []byte("true"), "JSON object"},
			{"array schema", []byte("[]"), "JSON object"},
			{"malformed JSON", []byte(`{"type":`), "invalid JSON"},
			{"trailing tokens", []byte(`{"type":"object"} extra`), "trailing"},
			{"unsupported draft-04", []byte(`{"$schema":"http://json-schema.org/draft-04/schema#","type":"object"}`), "unsupported JSON Schema dialect"},
			{"unsupported draft-2019-09", []byte(`{"$schema":"https://json-schema.org/draft/2019-09/schema","type":"object"}`), "unsupported JSON Schema dialect"},
			{"unsupported custom dialect", []byte(`{"$schema":"https://example.com/custom-schema","type":"object"}`), "unsupported JSON Schema dialect"},
			{"unsupported format keyword", []byte(`{"type":"object","properties":{"email":{"type":"string","format":"email"}}}`), `unsupported keyword "format"`},
			{"unsupported contentEncoding", []byte(`{"type":"string","contentEncoding":"base64"}`), `unsupported keyword "contentEncoding"`},
			{"unsupported contentMediaType", []byte(`{"type":"string","contentMediaType":"application/json"}`), `unsupported keyword "contentMediaType"`},
			{"unsupported $vocabulary", []byte(`{"$vocabulary":{"https://example.com/vocab":true},"type":"object"}`), `unsupported keyword "$vocabulary"`},
			{"unknown typo keyword", []byte(`{"type":"object","requird":["a"]}`), `unsupported schema keyword "requird"`},
			{"unsupported $recursiveRef", []byte(`{"$recursiveRef":"#"}`), `unsupported schema keyword "$recursiveRef"`},
			{"external https $ref", []byte(`{"$ref":"https://example.com/schema.json"}`), "external $ref"},
			{"external file $ref", []byte(`{"type":"object","properties":{"x":{"$ref":"file:///etc/passwd"}}}`), "external $ref"},
			{"external relative $ref", []byte(`{"type":"object","properties":{"x":{"$ref":"./other.json#/$defs/Foo"}}}`), "external $ref"},
			{"external $dynamicRef", []byte(`{"$dynamicRef":"https://example.com/dyn#meta"}`), "external $dynamicRef"},
			{"dangling local $ref", []byte(`{"$ref":"#/$defs/DoesNotExist"}`), "invalid or unresolvable"},
			{"invalid regex pattern", []byte(`{"type":"string","pattern":"[unclosed"}`), "invalid or unresolvable"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := CompileOutputSchema("test", tc.raw)
				if err == nil {
					t.Fatalf("expected compile error for %s", tc.name)
				}
				var cfgErr *ConfigError
				if !errors.As(err, &cfgErr) {
					t.Fatalf("expected *ConfigError, got %T: %v", err, err)
				}
				if !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
				}
			})
		}
	})

	t.Run("LoadOutputSchemaFile reads valid file and rejects missing file", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "my-report.schema.json")
		if err := os.WriteFile(p, []byte("\xEF\xBB\xBF{\"type\":\"object\",\"properties\":{\"ok\":{\"type\":\"boolean\"}},\"required\":[\"ok\"],\"additionalProperties\":false}"), 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := LoadOutputSchemaFile(p)
		if err != nil {
			t.Fatalf("LoadOutputSchemaFile: %v", err)
		}
		if s.WireName() != "my-report_schema" {
			t.Fatalf("WireName = %q, want my-report_schema", s.WireName())
		}
		if _, err := LoadOutputSchemaFile(filepath.Join(dir, "missing.json")); err == nil {
			t.Fatalf("expected error for missing schema file")
		}
	})
}

func TestProtocolNativeOutputSchemaEncodingAndToolPreservation(t *testing.T) {
	strictSchema, err := CompileOutputSchema("result", []byte(`{
		"type": "object",
		"properties": {"answer": {"type": "integer"}},
		"required": ["answer"],
		"additionalProperties": false
	}`))
	if err != nil {
		t.Fatalf("CompileOutputSchema strict: %v", err)
	}
	nonStrictSchema, err := CompileOutputSchema("flexible", []byte(`{
		"type": "object",
		"properties": {"score": {"type": "integer", "minimum": 0}},
		"required": ["score"]
	}`))
	if err != nil {
		t.Fatalf("CompileOutputSchema non-strict: %v", err)
	}
	runCodeTool := ToolDef{
		Name:        "run_code",
		Description: "Run JS",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"code":{"type":"string"}},"required":["code"]}`),
	}

	t.Run("OpenAI Chat native response_format (strict vs non-strict) with tools and prompt fallback", func(t *testing.T) {
		okChat := MockStep{
			Chunks: []MockChunk{
				{Data: `{"id":"c1","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"run_code","arguments":"{\"code\":\"6*7\"}"}}]},"finish_reason":"tool_calls"}]}`},
				{Data: `[DONE]`},
			},
		}
		handler := NewMockHandler(okChat, okChat, okChat)
		client, _ := newOpenAITestClient(t, handler, "sk-oai-schema")

		// 1. Supported model (gpt-4o) + strict schema -> response_format strict:true + tools preserved + tool_call succeeds.
		resp1, err := client.Stream(context.Background(), Request{
			Model:        "gpt-4o",
			System:       "Base system.",
			Messages:     []Message{TextMessage(RoleUser, "compute")},
			Tools:        []ToolDef{runCodeTool},
			OutputSchema: strictSchema,
		}, nil)
		if err != nil || len(resp1.ToolCalls) != 1 {
			t.Fatalf("step 1 err=%v calls=%+v", err, resp1.ToolCalls)
		}

		// 2. Supported model (gpt-5) + non-strict schema -> response_format strict:false.
		if _, err := client.Stream(context.Background(), Request{
			Model:        "gpt-5",
			Messages:     []Message{TextMessage(RoleUser, "score")},
			Tools:        []ToolDef{runCodeTool},
			OutputSchema: nonStrictSchema,
		}, nil); err != nil {
			t.Fatalf("step 2 err=%v", err)
		}

		// 3. Unknown/unsupported model (deepseek-chat) -> omits response_format and injects prompt fallback.
		if _, err := client.Stream(context.Background(), Request{
			Model:        "deepseek-chat",
			System:       "Base system.",
			Messages:     []Message{TextMessage(RoleUser, "compute")},
			Tools:        []ToolDef{runCodeTool},
			OutputSchema: strictSchema,
		}, nil); err != nil {
			t.Fatalf("step 3 err=%v", err)
		}

		recs := handler.Recorded()
		if len(recs) != 3 {
			t.Fatalf("recorded %d requests, want 3", len(recs))
		}
		var req1, req2, req3 openAIRequest
		_ = json.Unmarshal(recs[0].Body, &req1)
		_ = json.Unmarshal(recs[1].Body, &req2)
		_ = json.Unmarshal(recs[2].Body, &req3)

		if req1.ResponseFormat == nil || req1.ResponseFormat.Type != "json_schema" || req1.ResponseFormat.JSONSchema == nil ||
			req1.ResponseFormat.JSONSchema.Name != "result" || req1.ResponseFormat.JSONSchema.Strict == nil || !*req1.ResponseFormat.JSONSchema.Strict {
			t.Fatalf("req1 unexpected response_format: %+v", req1.ResponseFormat)
		}
		if len(req1.Tools) != 1 || req1.Tools[0].Function.Name != "run_code" {
			t.Fatalf("req1 dropped run_code tool: %+v", req1.Tools)
		}
		if req2.ResponseFormat == nil || req2.ResponseFormat.JSONSchema == nil || req2.ResponseFormat.JSONSchema.Strict == nil || *req2.ResponseFormat.JSONSchema.Strict {
			t.Fatalf("req2 expected strict=false response_format, got %+v", req2.ResponseFormat)
		}
		if req3.ResponseFormat != nil {
			t.Fatalf("req3 (deepseek-chat) should omit response_format, got %+v", req3.ResponseFormat)
		}
		if len(req3.Messages) == 0 || !strings.Contains(req3.Messages[0].Content.(string), "[Output Schema Requirement]") || len(req3.Tools) != 1 {
			t.Fatalf("req3 expected prompt fallback + tools intact: %+v", req3)
		}
	})

	t.Run("OpenAI Responses native text.format with tools and prompt fallback", func(t *testing.T) {
		okResp := MockStep{
			Chunks: []MockChunk{
				{Event: "response.output_item.added", Data: `{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","status":"in_progress","call_id":"call_1","name":"run_code","arguments":""}}`},
				{Event: "response.function_call_arguments.done", Data: `{"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":0,"arguments":"{\"code\":\"6*7\"}"}`},
				{Event: "response.output_item.done", Data: `{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_1","name":"run_code","arguments":"{\"code\":\"6*7\"}"}}`},
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"resp_1","model":"gpt-5","status":"completed"}}`},
			},
		}
		handler := NewMockHandler(okResp, okResp)
		client, _ := newOpenAIResponsesTestClient(t, handler, "gpt-5", "sk-resp-schema")

		// 1. Supported model (gpt-5) -> text.format json_schema + run_code tool preserved.
		resp1, err := client.Stream(context.Background(), Request{
			Model:        "gpt-5",
			System:       "Base.",
			Messages:     []Message{TextMessage(RoleUser, "compute")},
			Tools:        []ToolDef{runCodeTool},
			OutputSchema: strictSchema,
		}, nil)
		if err != nil || len(resp1.ToolCalls) != 1 {
			t.Fatalf("step 1 err=%v calls=%+v", err, resp1.ToolCalls)
		}

		// 2. Unknown gateway model -> omits text.format and appends prompt fallback to instructions.
		if _, err := client.Stream(context.Background(), Request{
			Model:        "custom-responses-model",
			System:       "Base.",
			Messages:     []Message{TextMessage(RoleUser, "compute")},
			Tools:        []ToolDef{runCodeTool},
			OutputSchema: strictSchema,
		}, nil); err != nil {
			t.Fatalf("step 2 err=%v", err)
		}

		recs := handler.Recorded()
		var req1, req2 openAIResponsesRequest
		_ = json.Unmarshal(recs[0].Body, &req1)
		_ = json.Unmarshal(recs[1].Body, &req2)

		if req1.Text == nil || req1.Text.Format == nil || req1.Text.Format.Type != "json_schema" ||
			req1.Text.Format.Name != "result" || req1.Text.Format.Strict == nil || !*req1.Text.Format.Strict {
			t.Fatalf("req1 unexpected text.format: %+v", req1.Text)
		}
		if len(req1.Tools) != 1 || req1.Tools[0].Name != "run_code" {
			t.Fatalf("req1 dropped run_code tool: %+v", req1.Tools)
		}
		if req2.Text != nil || !strings.Contains(req2.Instructions, "[Output Schema Requirement]") || len(req2.Tools) != 1 {
			t.Fatalf("req2 expected prompt fallback in instructions + tools intact, got text=%+v instr=%q", req2.Text, req2.Instructions)
		}
	})

	t.Run("Anthropic native output_config.format (coexisting with effort) and legacy prompt fallback", func(t *testing.T) {
		okAnth := MockStep{
			Chunks: []MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"id":"m1","model":"claude-sonnet-4-6","usage":{"input_tokens":10,"output_tokens":1}}}`},
				{Event: "content_block_start", Data: `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"run_code","input":{}}}`},
				{Event: "content_block_delta", Data: `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"code\":\"6*7\"}"}}`},
				{Event: "content_block_stop", Data: `{"type":"content_block_stop","index":0}`},
				{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":10}}`},
				{Event: "message_stop", Data: `{"type":"message_stop"}`},
			},
		}
		handler := NewMockHandler(okAnth, okAnth)
		client, _ := newAnthropicTestClient(t, handler, "sk-ant-schema")

		// 1. Claude Sonnet 4.6 with EffortHigh + OutputSchema -> output_config has BOTH effort and format, tools intact.
		resp1, err := client.Stream(context.Background(), Request{
			Model:        "claude-sonnet-4-6",
			System:       "Base.",
			Messages:     []Message{TextMessage(RoleUser, "compute")},
			Tools:        []ToolDef{runCodeTool},
			Effort:       EffortHigh,
			OutputSchema: strictSchema,
		}, nil)
		if err != nil || len(resp1.ToolCalls) != 1 {
			t.Fatalf("step 1 err=%v calls=%+v", err, resp1.ToolCalls)
		}

		// 2. Legacy Claude 3.5 Sonnet (StructuredOutput: unsupported) -> omits output_config.format and appends prompt fallback.
		if _, err := client.Stream(context.Background(), Request{
			Model:        "claude-3-5-sonnet-20241022",
			System:       "Base.",
			Messages:     []Message{TextMessage(RoleUser, "compute")},
			Tools:        []ToolDef{runCodeTool},
			OutputSchema: strictSchema,
		}, nil); err != nil {
			t.Fatalf("step 2 err=%v", err)
		}

		recs := handler.Recorded()
		var req1, req2 anthropicRequest
		_ = json.Unmarshal(recs[0].Body, &req1)
		_ = json.Unmarshal(recs[1].Body, &req2)

		if req1.OutputConfig == nil || req1.OutputConfig.Effort != "high" ||
			req1.OutputConfig.Format == nil || req1.OutputConfig.Format.Type != "json_schema" {
			t.Fatalf("req1 expected output_config with effort+format, got %+v", req1.OutputConfig)
		}
		if len(req1.Tools) != 1 || req1.Tools[0].Name != "run_code" {
			t.Fatalf("req1 dropped run_code tool: %+v", req1.Tools)
		}
		if req2.OutputConfig != nil && req2.OutputConfig.Format != nil {
			t.Fatalf("req2 (claude-3-5) should omit output_config.format, got %+v", req2.OutputConfig)
		}
		if req2.System == nil || !strings.Contains(req2.System.Text, "[Output Schema Requirement]") || len(req2.Tools) != 1 {
			t.Fatalf("req2 expected prompt fallback in system + tools intact, got sys=%+v", req2.System)
		}
	})
}

func TestOutputSchemaReviewRegressions(t *testing.T) {
	t.Run("nil OutputSchema ValidateJSON returns ConfigError without panicking", func(t *testing.T) {
		var nilSchema *OutputSchema
		err := nilSchema.ValidateJSON(`{}`)
		if err == nil {
			t.Fatalf("expected error on nil OutputSchema.ValidateJSON")
		}
		var cfgErr *ConfigError
		if !errors.As(err, &cfgErr) {
			t.Fatalf("expected *ConfigError, got %T: %v", err, err)
		}
	})

	t.Run("large integers beyond 2^53 validated with exact precision via json.Number", func(t *testing.T) {
		s, err := CompileOutputSchema("bigint", []byte(`{
			"type": "object",
			"properties": {"id": {"type": "integer", "maximum": 9007199254740992}},
			"required": ["id"],
			"additionalProperties": false
		}`))
		if err != nil {
			t.Fatalf("CompileOutputSchema: %v", err)
		}
		if err := s.ValidateJSON(`{"id":9007199254740992}`); err != nil {
			t.Fatalf("expected 9007199254740992 to pass: %v", err)
		}
		if err := s.ValidateJSON(`{"id":9007199254740993}`); err == nil {
			t.Fatalf("expected 9007199254740993 (> maximum 9007199254740992) to fail without float64 rounding")
		}
	})

	t.Run("direct circular $ref rejected while productive recursive schema works", func(t *testing.T) {
		if _, err := CompileOutputSchema("self", []byte(`{"$ref":"#"}`)); err == nil {
			t.Fatalf("expected error for direct self-referential cycle")
		}
		if _, err := CompileOutputSchema("mutual", []byte(`{"$defs":{"a":{"$ref":"#/$defs/b"},"b":{"$ref":"#/$defs/a"}},"$ref":"#/$defs/a"}`)); err == nil {
			t.Fatalf("expected error for mutual non-productive $ref cycle")
		}
		tree, err := CompileOutputSchema("tree", []byte(`{
			"type": "object",
			"properties": {
				"name": {"type": "string"},
				"child": {"$ref": "#"}
			},
			"required": ["name"]
		}`))
		if err != nil {
			t.Fatalf("productive recursive tree schema should compile: %v", err)
		}
		if err := tree.ValidateJSON(`{"name":"root","child":{"name":"leaf"}}`); err != nil {
			t.Fatalf("valid tree instance failed: %v", err)
		}
	})

	t.Run("concurrent ValidateJSON across cloned schemas is race-free", func(t *testing.T) {
		s, err := CompileOutputSchema("conc", []byte(`{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"],"additionalProperties":false}`))
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			cp := s.Clone()
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 20; j++ {
					if err := cp.ValidateJSON(`{"n":1}`); err != nil {
						t.Errorf("concurrent valid failed: %v", err)
					}
					if err := cp.ValidateJSON(`{"n":"bad"}`); err == nil {
						t.Errorf("concurrent invalid passed")
					}
				}
			}()
		}
		wg.Wait()
	})

	t.Run("provider-prefixed models match DefaultCapabilities consistently", func(t *testing.T) {
		if c := DefaultCapabilities(ProtocolOpenAI, "openai/gpt-5"); !c.StructuredOutput.IsSupported() || !c.Reasoning.IsSupported() {
			t.Fatalf("DefaultCapabilities(openai, openai/gpt-5) = %+v", c)
		}
		if c := DefaultCapabilities(ProtocolOpenAIResponses, "openai/gpt-5"); !c.StructuredOutput.IsSupported() || !c.Reasoning.IsSupported() {
			t.Fatalf("DefaultCapabilities(openai-responses, openai/gpt-5) = %+v", c)
		}
		if c := DefaultCapabilities(ProtocolAnthropic, "anthropic/claude-sonnet-4-6"); !c.StructuredOutput.IsSupported() || !c.Reasoning.IsSupported() {
			t.Fatalf("DefaultCapabilities(anthropic, anthropic/claude-sonnet-4-6) = %+v", c)
		}
		if c := DefaultCapabilities(ProtocolAnthropic, "us.anthropic.claude-sonnet-4-5-20250929-v1:0"); !c.StructuredOutput.IsSupported() {
			t.Fatalf("DefaultCapabilities(anthropic, bedrock claude-sonnet-4-5) = %+v", c)
		}
	})

	t.Run("non-strict schema uses prompt fallback on Anthropic and non-object root uses prompt fallback on OpenAI", func(t *testing.T) {
		nonStrictObj, err := CompileOutputSchema("ns", []byte(`{"type":"object","properties":{"x":{"type":"integer","minimum":1}},"required":["x"]}`))
		if err != nil {
			t.Fatal(err)
		}
		arraySchema, err := CompileOutputSchema("arr", []byte(`{"type":"array","items":{"type":"string"}}`))
		if err != nil {
			t.Fatal(err)
		}

		// Anthropic: non-strict schema avoids 400 by falling back to prompt instruction.
		anthHandler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "message_start", Data: `{"type":"message_start","message":{"id":"m1","model":"claude-sonnet-4-6","usage":{"input_tokens":10,"output_tokens":1}}}`},
				{Event: "message_delta", Data: `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`},
				{Event: "message_stop", Data: `{"type":"message_stop"}`},
			},
		})
		anthClient, _ := newAnthropicTestClient(t, anthHandler, "sk-ant-fb")
		if _, err := anthClient.Stream(context.Background(), Request{
			Model:        "claude-sonnet-4-6",
			Messages:     []Message{TextMessage(RoleUser, "hi")},
			OutputSchema: nonStrictObj,
		}, nil); err != nil {
			t.Fatalf("anthropic stream: %v", err)
		}
		var sentAnth anthropicRequest
		_ = json.Unmarshal(anthHandler.Recorded()[0].Body, &sentAnth)
		if sentAnth.OutputConfig != nil && sentAnth.OutputConfig.Format != nil {
			t.Fatalf("Anthropic should use prompt fallback for non-strict schema, got %+v", sentAnth.OutputConfig)
		}
		if sentAnth.System == nil || !strings.Contains(sentAnth.System.Text, "[Output Schema Requirement]") {
			t.Fatalf("Anthropic missing prompt fallback: %+v", sentAnth.System)
		}

		// OpenAI Responses: top-level array schema falls back to prompt instruction.
		respHandler := NewMockHandler(MockStep{
			Chunks: []MockChunk{
				{Event: "response.completed", Data: `{"type":"response.completed","response":{"id":"r1","model":"gpt-5","status":"completed"}}`},
			},
		})
		respClient, _ := newOpenAIResponsesTestClient(t, respHandler, "gpt-5", "sk-resp-fb")
		if _, err := respClient.Stream(context.Background(), Request{
			Model:        "gpt-5",
			Messages:     []Message{TextMessage(RoleUser, "hi")},
			OutputSchema: arraySchema,
		}, nil); err != nil {
			t.Fatalf("responses stream: %v", err)
		}
		var sentResp openAIResponsesRequest
		_ = json.Unmarshal(respHandler.Recorded()[0].Body, &sentResp)
		if sentResp.Text != nil || !strings.Contains(sentResp.Instructions, "[Output Schema Requirement]") {
			t.Fatalf("Responses should use prompt fallback for array root schema, got text=%+v instr=%q", sentResp.Text, sentResp.Instructions)
		}
	})
}
