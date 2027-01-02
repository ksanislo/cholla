package core

import (
	"context"
	"net/http"

	"github.com/thushan/olla/internal/core/domain"
)

// NoteSettled is the one place both engines say what an answer that has just ended means for
// the chat that sent it. status is the backend's status, or 0 when no answer came; breakErr is
// what a stream that broke said, and is nil when the answer came through whole. A chat leaves a
// host that failed it, and a host that answered starts afresh in the log of repeated failures.
func (h *RetryHandler) NoteSettled(ctx context.Context, endpoint *domain.Endpoint, status int, breakErr error) {
	if text, faulty := chatFault(ctx, status, breakErr); faulty {
		h.NoteChatFailure(ctx, endpoint, text)
		return
	}
	h.NoteChatSuccess(endpoint)
}

// chatFault says whether the answer that just ended is a failure of the host as far as the chat
// that sent it is concerned, and what of it to say. A 4xx is none: it is about the request.
func chatFault(ctx context.Context, status int, breakErr error) (string, bool) {
	progress := domain.RequestProgressFrom(ctx)
	if progress.Faultless() {
		// The host says the request itself is what went wrong, so another would do no better.
		return "", false
	}
	switch {
	case breakErr != nil:
		// A connection that broke is the host's fault while none of the answer's text has
		// reached the client. Once some has, the client holds part of an answer and the next
		// turn is a fresh question, not the same one sent twice.
		if progress.SaidAny() {
			return "", false
		}
		return breakErr.Error(), true
	case status >= http.StatusInternalServerError:
		// A 5xx that Cholla passes on. The refusal path never gets here. What the answer said
		// is more than the status: it names the fault.
		if text := progress.AnswerError(); text != "" {
			return text, true
		}
		return "HTTP " + http.StatusText(status), true
	case status >= http.StatusOK && status < http.StatusMultipleChoices && progress.EndedInError():
		// An error event inside a stream that was otherwise answered, relayed to the client
		// as it is. A 4xx says the same thing about the request, not the host.
		if progress.SaidAny() {
			return "", false
		}
		if text := progress.AnswerError(); text != "" {
			return text, true
		}
		return "error event in the answer", true
	}
	return "", false
}

// NoteChatFailure tells the sticky wrapper that endpoint failed the chat, so the next turn
// goes elsewhere if another host can serve it. Also logs repeated failures across chats.
func (h *RetryHandler) NoteChatFailure(ctx context.Context, endpoint *domain.Endpoint, errorText string) {
	if endpoint == nil || h.selector == nil {
		return
	}
	// Rule 6: a peer is not left out as a whole for a failure of one of its hosts.
	if endpoint.Peer {
		return
	}
	if notifier, ok := h.selector.(domain.FailureNotifier); ok {
		notifier.NoteFailure(ctx, endpoint)
	}
	h.failureTracker.NoteFailure(ctx, endpoint, errorText, h.logger.Warn)
}

// NoteChatSuccess tells the failure tracker that a request succeeded on an endpoint.
func (h *RetryHandler) NoteChatSuccess(endpoint *domain.Endpoint) {
	if endpoint == nil {
		return
	}
	h.failureTracker.NoteSuccess(endpoint)
}
