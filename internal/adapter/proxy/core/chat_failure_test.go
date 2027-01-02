package core

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
)

// readAnswer runs the answer of a backend through the reader the engines use, as they do while
// it goes to the client, and returns the request's progress afterwards.
func readAnswer(t *testing.T, status int, contentType, body string) *domain.RequestProgress {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })

	progress := domain.NewRequestProgress(domain.RequestAbout{})
	ctx := domain.WithRequestProgress(t.Context(), progress)
	WatchAnswer(ctx, resp, &domain.Endpoint{Name: "a", URLString: srv.URL})
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	return progress
}

// The log of a host that fails several chats needs what the answer said, not only its status:
// "non-finite logits" is what tells an operator which part of the model is damaged.
func TestChatFault_CarriesWhatTheAnswerSaid(t *testing.T) {
	t.Parallel()

	const json = "application/json"
	const events = "text/event-stream"

	for _, tc := range []struct {
		name        string
		status      int
		contentType string
		body        string
		breakErr    error
		want        string
		faulty      bool
	}{
		{
			name: "a 500 whose body says why", status: http.StatusInternalServerError, contentType: json,
			body:   `{"error":{"message":"non-finite logits","type":"server_error"}}`,
			want:   "non-finite logits",
			faulty: true,
		},
		{
			name: "a 500 with no body to read", status: http.StatusInternalServerError, contentType: json,
			body: ``, want: "HTTP Internal Server Error", faulty: true,
		},
		{
			name: "an error event as the first thing in a stream", status: http.StatusOK, contentType: events,
			body:   "data: {\"type\":\"error\",\"error\":{\"message\":\"non-finite logits\"}}\n\n",
			want:   "non-finite logits",
			faulty: true,
		},
		{
			name: "an error event in Anthropic's own shape", status: http.StatusOK, contentType: events,
			body:   "data: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n",
			want:   "Overloaded",
			faulty: true,
		},
		{
			name: "a 400 about the request", status: http.StatusBadRequest, contentType: json,
			body: `{"error":{"message":"context length exceeded"}}`,
		},
		{
			name: "an answer that ended well", status: http.StatusOK, contentType: json,
			body: `{"choices":[{"message":{"content":"hello"}}]}`,
		},
		{
			name: "a stream that broke", status: 0, breakErr: errBroken,
			want: "connection reset by the host", faulty: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			if tc.contentType != "" {
				progress := readAnswer(t, tc.status, tc.contentType, tc.body)
				ctx = domain.WithRequestProgress(ctx, progress)
			}
			text, faulty := chatFault(ctx, tc.status, tc.breakErr)
			assert.Equal(t, tc.faulty, faulty)
			assert.Equal(t, tc.want, text)
		})
	}
}

var errBroken = brokenError("connection reset by the host")

type brokenError string

func (e brokenError) Error() string { return string(e) }

// Once some of the answer's text has gone to the client, what follows is not a failure of the
// host: the client holds part of an answer and its next turn is a fresh question.
func TestChatFault_TextAlreadyGone(t *testing.T) {
	t.Parallel()

	progress := readAnswer(t, http.StatusOK, "text/event-stream",
		"data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n"+
			"data: {\"type\":\"error\",\"error\":{\"message\":\"stream cut\"}}\n\n")
	require.True(t, progress.SaidAny(), "the test needs an answer that said something")
	ctx := domain.WithRequestProgress(t.Context(), progress)

	text, faulty := chatFault(ctx, http.StatusOK, nil)
	assert.False(t, faulty)
	assert.Empty(t, text)

	// The same, when the stream breaks after the text has gone.
	_, faulty = chatFault(ctx, 0, errBroken)
	assert.False(t, faulty)
}

// The text is kept short, so that one long body cannot fill the log.
func TestChatFault_TextIsCut(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("é", maxAnswerError*2)
	progress := readAnswer(t, http.StatusInternalServerError, "application/json", `{"error":{"message":"`+long+`"}}`)
	text, faulty := chatFault(domain.WithRequestProgress(t.Context(), progress), http.StatusInternalServerError, nil)
	require.True(t, faulty)
	assert.LessOrEqual(t, len([]rune(text)), maxAnswerError)
	assert.Equal(t, strings.Repeat("é", maxAnswerError), text, "cut whole, not mid-rune")
}
