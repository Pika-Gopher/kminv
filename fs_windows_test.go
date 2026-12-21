//go:build windows

package kminv

import (
	"errors"
	"testing"

	"golang.org/x/sys/windows"
)

func TestRetryWindowsRename(t *testing.T) {
	tests := []struct {
		name    string
		results []error
		want    error
		calls   int
	}{
		{"immediate success", []error{nil}, nil, 1},
		{"transient access denied", []error{windows.ERROR_ACCESS_DENIED, nil}, nil, 2},
		{"transient sharing violation", []error{windows.ERROR_SHARING_VIOLATION, nil}, nil, 2},
		{"other error is not retried", []error{windows.ERROR_INVALID_PARAMETER, nil}, windows.ERROR_INVALID_PARAMETER, 1},
		{"persistent denial", []error{windows.ERROR_ACCESS_DENIED}, windows.ERROR_ACCESS_DENIED, windowsRenameAttempts},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls, pauses := 0, 0
			err := retryWindowsRename(func() error {
				i := calls
				calls++
				if i >= len(tt.results) {
					i = len(tt.results) - 1
				}
				return tt.results[i]
			}, func() { pauses++ })
			if !errors.Is(err, tt.want) || calls != tt.calls || pauses != tt.calls-1 {
				t.Fatalf("error=%v calls=%d pauses=%d", err, calls, pauses)
			}
		})
	}
}
