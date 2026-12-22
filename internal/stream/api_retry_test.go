package stream

import "testing"

// #489: the CLI announces each retry of a failed API request as a system
// api_retry event, whatever the failure: a connection error (error_status null,
// error "unknown"), a 5xx, a 529 or a 429 rate limit. Each opens a retry window.
// The next turn the CLI hands on, an assistant or user turn or the result, closes
// it. Every other event leaves the window as it is.
func TestAPIRetryEdge(t *testing.T) {
	for _, tc := range []struct {
		name string
		line string
		want RetryEdge
	}{
		{"connection error retry", `{"type":"system","subtype":"api_retry","attempt":3,"max_retries":10,"retry_delay_ms":2000,"error_status":null,"error":"unknown","session_id":"a1b2"}`, RetryOpen},
		{"rate limit retry", `{"type":"system","subtype":"api_retry","attempt":1,"max_retries":10,"retry_delay_ms":60000,"error_status":429,"error":"rate_limit"}`, RetryOpen},
		{"overloaded retry", `{"type":"system","subtype":"api_retry","attempt":2,"max_retries":10,"retry_delay_ms":4000,"error_status":529,"error":"server_error"}`, RetryOpen},
		{"assistant turn", `{"type":"assistant","message":{"model":"claude-opus-5-5","content":[{"type":"tool_use","name":"Bash"}]}}`, RetryClose},
		{"synthetic API-error turn", `{"type":"assistant","message":{"model":"<synthetic>","content":[{"type":"text","text":"API Error: Can't reach the API server"}]},"error":"server_error","is_api_error_message":true}`, RetryClose},
		{"user turn", `{"type":"user","message":{"content":[{"type":"tool_result"}]}}`, RetryClose},
		{"result", `{"type":"result","subtype":"success","is_error":false,"result":"done"}`, RetryClose},
		{"init", `{"type":"system","subtype":"init","session_id":"a1b2"}`, RetryNone},
		{"model fallback", `{"type":"system","subtype":"model_fallback","original_model":"a","fallback_model":"b"}`, RetryNone},
		{"compact boundary", `{"type":"system","subtype":"compact_boundary"}`, RetryNone},
		{"rate limit event", `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning"}}`, RetryNone},
		{"tool use summary", `{"type":"tool_use_summary","summary":"ran tests"}`, RetryNone},
		{"api_retry subtype on another type", `{"type":"assistant_retry","subtype":"api_retry"}`, RetryNone},
		{"malformed", `{"type":"system","subtype":"api_retry"`, RetryNone},
		{"empty", ``, RetryNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := APIRetryEdge(tc.line); got != tc.want {
				t.Errorf("APIRetryEdge = %v, want %v", got, tc.want)
			}
		})
	}
}
