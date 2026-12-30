package common

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestMakeUserFriendlyErrorEOFPreservesCauseAcrossContexts(t *testing.T) {
	tests := []struct {
		name           string
		duration       time.Duration
		errorContext   string
		expectedPhrase string
	}{
		{
			name:           "short streaming response",
			duration:       4 * time.Second,
			errorContext:   "streaming",
			expectedPhrase: "response ended prematurely",
		},
		{
			name:           "long streaming response",
			duration:       5 * time.Second,
			errorContext:   "streaming",
			expectedPhrase: "response stream ended unexpectedly",
		},
		{
			name:           "non streaming response",
			duration:       10 * time.Second,
			errorContext:   "backend",
			expectedPhrase: "AI backend ended communication unexpectedly",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cause := fmt.Errorf("round trip failed: %w", io.EOF)
			result := MakeUserFriendlyError(cause, tt.duration, tt.errorContext, 30*time.Second)

			if result == nil {
				t.Fatal("expected user-friendly error")
			}
			if !errors.Is(result, cause) {
				t.Fatalf("expected result to preserve wrapped cause, got: %v", result)
			}
			if !errors.Is(result, io.EOF) {
				t.Fatalf("expected result to preserve io.EOF, got: %v", result)
			}
			if !strings.Contains(result.Error(), tt.expectedPhrase) {
				t.Errorf("expected error to contain %q, got: %s", tt.expectedPhrase, result)
			}
		})
	}
}

func TestMakeUserFriendlyError_DialTimeout(t *testing.T) {
	// A real dial, because Go's own timeout error has the odd property of also
	// matching context.DeadlineExceeded.
	_, dialErr := (&net.Dialer{Timeout: time.Nanosecond}).DialContext(t.Context(), "tcp", "127.0.0.1:9")
	if !errors.Is(dialErr, context.DeadlineExceeded) {
		t.Fatalf("precondition: want a dial timeout, got %v", dialErr)
	}

	got := MakeUserFriendlyError(dialErr, 3*time.Second, "backend", time.Minute)
	if !errors.Is(got, ErrDialTimeout) {
		t.Errorf("dial timeout lost its marker: %v", got)
	}
	if errors.Is(got, context.DeadlineExceeded) {
		t.Errorf("dial timeout must not look like a request deadline: %v", got)
	}

	for name, err := range map[string]error{
		"request deadline": context.DeadlineExceeded,
		"read timeout":     &net.OpError{Op: "read", Err: context.DeadlineExceeded},
		"dial refused":     &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED},
	} {
		if errors.Is(MakeUserFriendlyError(err, time.Second, "backend", time.Minute), ErrDialTimeout) {
			t.Errorf("%s must not be marked as a dial timeout", name)
		}
	}
}
