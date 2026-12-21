package gate

import "testing"

func TestIsAmbiguousPrecommitErrorFrame(t *testing.T) {
	cases := []struct {
		name   string
		frame  PrecommitError
		accept bool
	}{
		{
			name: "generic SSE error without codes",
			frame: PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"error","error":{"message":"upstream unavailable"}}`,
			},
			accept: true,
		},
		{
			name: "generic payload error without code",
			frame: PrecommitError{
				Reason:    FailGateError,
				FrameData: `{"type":"error","error":{"message":"temporary failure"}}`,
			},
			accept: true,
		},
		{
			name: "top-level auth code is not ambiguous",
			frame: PrecommitError{
				Reason: FailGateError, FrameEvent: "error",
				FrameData: `{"type":"error","code":"invalid_api_key","message":"rejected"}`,
			},
		},
		{
			name: "top-level quota status is not ambiguous",
			frame: PrecommitError{
				Reason: FailGateError, FrameEvent: "error",
				FrameData: `{"type":"error","status":429,"message":"rejected"}`,
			},
		},
		{
			name: "malformed error payload is not ambiguous",
			frame: PrecommitError{
				Reason: FailGateError, FrameEvent: "error",
				FrameData: `{"type":"error","error":"invalid_api_key"}`,
			},
		},
		{
			name: "explicit auth error is not ambiguous",
			frame: PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"error","error":{"type":"authentication_error","message":"rejected"}}`,
			},
		},
		{
			name: "explicit quota error is not ambiguous",
			frame: PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"error","error":{"code":"insufficient_quota","message":"quota"}}`,
			},
		},
		{
			name: "explicit 4xx status is not ambiguous",
			frame: PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"error","error":{"status_code":429,"message":"slow down"}}`,
			},
		},
		{
			name: "explicit server_error is not ambiguous",
			frame: PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"error","error":{"code":"server_error","message":"failed"}}`,
			},
		},
		{
			name: "response.failed is outside the generic event error scope",
			frame: PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "response.failed",
				FrameData:  `{"type":"response.failed","response":{"error":{"message":"failed"}}}`,
			},
		},
		{
			name: "conflicting event declarations are rejected",
			frame: PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"response.failed","error":{"message":"failed"}}`,
			},
		},
		{
			name: "malformed frame is rejected",
			frame: PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `not-json`,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsAmbiguousPrecommitErrorFrame(&tc.frame); got != tc.accept {
				t.Fatalf("IsAmbiguousPrecommitErrorFrame = %v, want %v", got, tc.accept)
			}
		})
	}
}
