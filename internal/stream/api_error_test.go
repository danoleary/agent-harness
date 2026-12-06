package stream

import "testing"

// The #486 incident: the host lost DNS mid-review, the CLI spent its api_retry
// budget and ended the session on the synthetic API-error turn it builds for a
// connection error (error "server_error", no typed api_error), then the result
// with terminal_reason "api_error". Either line is the transport-error signal.
func TestIsAPITransportErrorDetectsTheConnectionFailure(t *testing.T) {
	const text = "API Error: Can't reach the API server — check your internet or DNS (ENOTFOUND)"
	turn := mustJSON(t, map[string]any{
		"type":                 "assistant",
		"is_api_error_message": true,
		"error":                "server_error",
		"message": map[string]any{
			"model":   "<synthetic>",
			"content": []any{map[string]any{"type": "text", "text": text}},
		},
	})
	result := mustJSON(t, map[string]any{
		"type": "result", "subtype": "success", "is_error": true,
		"result": text, "terminal_reason": "api_error",
	})
	overloaded := mustJSON(t, map[string]any{
		"type": "assistant", "is_api_error_message": true, "error": "overloaded",
		"message": map[string]any{"model": "<synthetic>", "content": []any{map[string]any{"type": "text", "text": "API Error: 529 Overloaded"}}},
	})
	noResponse := mustJSON(t, map[string]any{
		"type": "assistant", "is_api_error_message": true, "error": "server_error", "api_error": "no_response",
		"message": map[string]any{"model": "<synthetic>", "content": []any{map[string]any{"type": "text", "text": "API Error: Request timed out"}}},
	})
	// The CLI's other connection-failure wordings, which a result event carries
	// as text alone.
	resultSays := func(text string) string {
		return mustJSON(t, map[string]any{
			"type": "result", "subtype": "success", "is_error": true,
			"result": "API Error: " + text, "terminal_reason": "api_error",
		})
	}
	for name, line := range map[string]string{
		"connection-error turn": turn,
		"api_error result":      result,
		"connection lost":       resultSays("Connection to the API was lost (ECONNRESET). This is usually temporary — try again."),
		"request timed out":     resultSays("Request timed out. Check your internet connection and proxy settings"),
		"overloaded turn":       overloaded,
		"no_response turn":      noResponse,
	} {
		if !IsAPITransportError(line) {
			t.Errorf("%s should be an API transport error", name)
		}
	}
}

// terminal_reason "api_error" ends the query loop on every API-error turn, a
// rejected credential and a spent usage window included. Only an error the API
// host may answer once it is reachable again is the transport class; the rest
// fail the same way on a re-launch, and the spending cap keeps its own class.
func TestIsAPITransportErrorRejectsOtherAPIErrors(t *testing.T) {
	turn := func(errClass, apiError, text string) string {
		e := map[string]any{
			"type": "assistant", "is_api_error_message": true, "error": errClass,
			"message": map[string]any{"model": "<synthetic>", "content": []any{map[string]any{"type": "text", "text": text}}},
		}
		if apiError != "" {
			e["api_error"] = apiError
		}
		return mustJSON(t, e)
	}
	result := func(reason, text string) string {
		return mustJSON(t, map[string]any{
			"type": "result", "subtype": "success", "is_error": true, "result": text, "terminal_reason": reason,
		})
	}
	for name, line := range map[string]string{
		"authentication_failed":  turn("authentication_failed", "", "API Error: 401 Invalid authentication credentials"),
		"billing_error":          turn("billing_error", "", "API Error: Credit balance is too low"),
		"rate_limit (cap)":       turn("rate_limit", "", "You've hit your session limit · resets 3am (UTC)"),
		"invalid_request":        turn("invalid_request", "", "API Error: 400 prompt is too long"),
		"model_not_found":        turn("model_not_found", "", "API Error: model not found"),
		"unknown":                turn("unknown", "", "API Error: something"),
		"max_output_tokens":      turn("max_output_tokens", "", "API Error: output limit"),
		"cloud_credential_error": turn("cloud_credential_error", "", "API Error: Could not load credentials"),
		"tls_untrusted_ca":       turn("server_error", "tls_untrusted_ca", "API Error: Unable to connect to API: Self-signed certificate detected"),
		"gateway_content_type":   turn("server_error", "gateway_content_type", "API Error: unexpected content type"),
		"not an api-error turn": mustJSON(t, map[string]any{
			"type": "assistant", "error": "server_error",
			"message": map[string]any{"model": "claude-opus-5-5", "content": []any{map[string]any{"type": "text", "text": "Can't reach the API server, says the ticket"}}},
		}),
		"api_error result, auth text": result("api_error", "API Error: 401 Invalid authentication credentials"),
		"api_error result, cap text":  result("api_error", "You've hit your session limit · resets 3am (UTC)"),
		"completed result":            result("completed", "Can't reach the API server — check your internet or DNS (ENOTFOUND)"),
		"model_error result":          result("model_error", "Unable to connect to API (ECONNRESET)"),
		"malformed":                   "{not json",
		"empty":                       "",
	} {
		if IsAPITransportError(line) {
			t.Errorf("%s should not be an API transport error", name)
		}
	}
}
