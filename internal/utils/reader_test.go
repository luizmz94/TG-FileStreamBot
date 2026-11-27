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

func TestChunkSizeForRange(t *testing.T) {
	const kb, mb = int64(1024), int64(1024 * 1024)
	cases := []struct {
		start, end, want int64
	}{
		{0, 1, 4 * kb},             // player probe bytes=0-1
		{0, 4095, 4 * kb},          // exactly one 4 KB block
		{4095, 4096, 8 * kb},       // straddles a 4 KB boundary
		{16043, 262143, 256 * kb},  // AVPlayer-style small range
		{16043, 393215, 512 * kb},  //
		{0, mb - 1, mb},            // exactly 1 MB
		{100000000, 101048575, mb}, // unaligned 1 MB range spans two blocks
		{0, 700 * mb, mb},          // continuous transfer
		{5, 4, mb},                 // invalid range: keep default
	}
	for _, c := range cases {
		got := chunkSizeForRange(c.start, c.end)
		if got != c.want {
			t.Errorf("chunkSizeForRange(%d, %d) = %d, want %d", c.start, c.end, got, c.want)
		}
		// Telegram constraints.
		if got%(4*kb) != 0 || mb%got != 0 {
			t.Errorf("size %d violates upload.getFile limits", got)
		}
		if got < mb && c.start/got != c.end/got {
			t.Errorf("range %d-%d does not fit one %d block", c.start, c.end, got)
		}
	}
}
