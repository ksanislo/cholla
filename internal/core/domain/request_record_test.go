package domain

import "testing"

func TestRequestOutcome_End(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		answer, want RequestEnd
		outcome      RequestOutcome
	}{
		{outcome: RequestOutcome{Status: 200}, answer: EndToolCall, want: EndToolCall},
		{outcome: RequestOutcome{Status: 200}, want: EndUnknown},
		{outcome: RequestOutcome{Status: 200, Failed: true}, answer: EndAnswer, want: EndError},
		{outcome: RequestOutcome{}, want: EndError},
		{outcome: RequestOutcome{Status: 502}, answer: EndAnswer, want: EndError},
		{outcome: RequestOutcome{Status: 200, ClientGone: true}, want: EndClientGone},
		{outcome: RequestOutcome{Status: 200, ClientGone: true, Failed: true}, answer: EndAnswer, want: EndAnswer},
		// The client left while it waited, and the 502 is what it would have been told.
		{outcome: RequestOutcome{Status: 502, ClientGone: true}, want: EndClientGone},
		// A client that leaves as soon as it has the error.
		{outcome: RequestOutcome{Status: 502, ClientGone: true, Answering: true}, want: EndError},
		{outcome: RequestOutcome{Status: 502, ClientGone: true}, answer: EndAnswer, want: EndError},
	} {
		if got := tt.outcome.End(tt.answer); got != tt.want {
			t.Errorf("%+v after %q: got %q, want %q", tt.outcome, tt.answer, got, tt.want)
		}
	}
}
