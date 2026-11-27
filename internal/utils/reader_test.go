package utils

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/gotd/td/tgerr"
)

func TestIsRetryableChunkError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"canceled", context.Canceled, false},
		{"deadline", fmt.Errorf("wrap: %w", context.DeadlineExceeded), true},
		{"telegram -503 timeout", tgerr.New(-503, "Timeout"), true},
		{"telegram 500", tgerr.New(500, "INTERNAL"), true},
		{"file reference expired", tgerr.New(400, "FILE_REFERENCE_EXPIRED"), false},
		{"wrapped 400", fmt.Errorf("x: %w", tgerr.New(400, "LOCATION_INVALID")), false},
		{"network", errors.New("connection reset by peer"), true},
	}
	for _, c := range cases {
		if got := isRetryableChunkError(c.err); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
