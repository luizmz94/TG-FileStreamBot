package utils

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"EverythingSuckz/fsb/config"

	"github.com/celestix/gotgproto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"go.uber.org/zap"
)

// Backoff between chunk retries. Kept short on purpose: by the time a chunk is
// retried the HTTP headers are already sent and the player is waiting.
const (
	chunkRetryInitialBackoff = 200 * time.Millisecond
	chunkRetryMaxBackoff     = 2 * time.Second
)

type telegramReader struct {
	ctx           context.Context
	log           *zap.Logger
	client        *gotgproto.Client
	location      tg.InputFileLocationClass
	start         int64
	end           int64
	next          func() ([]byte, error)
	buffer        []byte
	bytesread     int64
	chunkSize     int64
	i             int64
	contentLength int64

	// Read-ahead: prefetch next chunk while current one is being consumed
	prefetchOnce sync.Once
	prefetchBuf  []byte
	prefetchErr  error
	prefetchDone chan struct{}
}

func (*telegramReader) Close() error {
	return nil
}

func NewTelegramReader(
	ctx context.Context,
	client *gotgproto.Client,
	location tg.InputFileLocationClass,
	start int64,
	end int64,
	contentLength int64,
) (io.ReadCloser, error) {

	r := &telegramReader{
		ctx:           ctx,
		log:           Logger.Named("telegramReader"),
		location:      location,
		client:        client,
		start:         start,
		end:           end,
		chunkSize:     chunkSizeForRange(start, end),
		contentLength: contentLength,
	}
	r.log.Sugar().Debug("Start")
	r.next = r.partStream()
	return r, nil
}

const (
	maxChunkSize = int64(1024 * 1024) // upload.getFile hard maximum
	minChunkSize = int64(4 * 1024)    // upload.getFile minimum granularity
)

// chunkSizeForRange picks the upload.getFile limit for a byte range.
//
// A single getFile call is serial per connection, so its latency grows with
// the bytes requested: a full 1 MB block costs ~0.7-0.8 s even when the client
// only asked for 2 bytes. Players issue many tiny ranges before playback
// (bytes=0-1 probes, moov atom lookups, seeks), so when the whole range fits
// inside one smaller aligned block we fetch just that block.
//
// Telegram's constraints hold for every power of two in [4 KB, 1 MB]: offset
// and limit are multiples of 4 KB, 1 MB is divisible by limit, and an aligned
// block never crosses a 1 MB boundary. Ranges that don't fit in one 1 MB
// block keep the 1 MB chunk size (best throughput for continuous transfers).
func chunkSizeForRange(start, end int64) int64 {
	if end < start {
		return maxChunkSize
	}
	for size := minChunkSize; size < maxChunkSize; size *= 2 {
		if start/size == end/size {
			return size
		}
	}
	return maxChunkSize
}

// startPrefetch kicks off an async fetch of the next chunk
func (r *telegramReader) startPrefetch() {
	r.prefetchDone = make(chan struct{})
	go func() {
		r.prefetchBuf, r.prefetchErr = r.next()
		close(r.prefetchDone)
	}()
}

func (r *telegramReader) Read(p []byte) (n int, err error) {

	if r.bytesread == r.contentLength {
		r.log.Sugar().Debug("EOF (bytesread == contentLength)")
		return 0, io.EOF
	}

	if r.i >= int64(len(r.buffer)) {
		// If we have a prefetch in flight, wait for it
		if r.prefetchDone != nil {
			<-r.prefetchDone
			r.buffer = r.prefetchBuf
			err = r.prefetchErr
			r.prefetchBuf = nil
			r.prefetchErr = nil
			r.prefetchDone = nil
			r.prefetchOnce = sync.Once{}
		} else {
			r.buffer, err = r.next()
		}

		r.log.Debug("Next Buffer", zap.Int64("len", int64(len(r.buffer))))
		if err != nil {
			return 0, err
		}
		if len(r.buffer) == 0 {
			r.next = r.partStream()
			r.buffer, err = r.next()
			if err != nil {
				return 0, err
			}
		}
		r.i = 0

		// Start prefetching the next chunk while this one is being consumed
		r.prefetchOnce.Do(func() {
			r.startPrefetch()
		})
	}
	n = copy(p, r.buffer[r.i:])
	r.i += int64(n)
	r.bytesread += int64(n)

	// If we've consumed most of the current buffer, ensure prefetch is running
	if r.prefetchDone == nil && r.i >= int64(len(r.buffer))/2 {
		r.prefetchOnce.Do(func() {
			r.startPrefetch()
		})
	}

	return n, nil
}

// isRetryableChunkError reports whether a failed upload.getFile is worth
// retrying on the same bot. Transient failures (per-attempt timeout, Telegram
// internal errors such as "-503 Timeout", network errors) are retried. Request
// errors (4xx, e.g. FILE_REFERENCE_EXPIRED) are not: they won't fix themselves
// and the caller has its own recovery (metadata refetch). FLOOD_WAIT is already
// handled by the floodwait middleware.
func isRetryableChunkError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if rpcErr, ok := tgerr.As(err); ok {
		return rpcErr.Code < 0 || rpcErr.Code >= 500
	}
	return true // deadline exceeded, connection errors, etc.
}

// chunk fetches one block, bounding each attempt with STREAM_CHUNK_TIMEOUT_SEC
// and retrying transient failures up to STREAM_CHUNK_MAX_RETRIES attempts.
// The reader runs on a background context (see CLAUDE.md), so without this a
// stalled RPC would hang the response forever and a single transient error
// would cut the stream mid-way.
func (r *telegramReader) chunk(offset int64, limit int64) ([]byte, error) {
	attempts := config.ValueOf.StreamChunkMaxRetries
	if attempts < 1 {
		attempts = 1
	}
	timeout := time.Duration(config.ValueOf.StreamChunkTimeoutSec) * time.Second
	backoff := chunkRetryInitialBackoff

	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		data, err := r.chunkOnce(offset, limit, timeout)
		if err == nil {
			if attempt > 1 {
				r.log.Info("Chunk fetched after retry",
					zap.Int64("offset", offset),
					zap.Int("attempt", attempt))
			}
			return data, nil
		}
		lastErr = err

		if attempt == attempts || !isRetryableChunkError(err) {
			break
		}
		r.log.Warn("Transient error fetching chunk, retrying",
			zap.Int64("offset", offset),
			zap.Int("attempt", attempt),
			zap.Duration("backoff", backoff),
			zap.Error(err))

		select {
		case <-time.After(backoff):
		case <-r.ctx.Done():
			return nil, r.ctx.Err()
		}
		backoff *= 2
		if backoff > chunkRetryMaxBackoff {
			backoff = chunkRetryMaxBackoff
		}
	}

	r.log.Error("Failed to fetch chunk from Telegram",
		zap.Int64("offset", offset),
		zap.Int64("limit", limit),
		zap.Error(lastErr))
	return nil, fmt.Errorf("telegram API error at offset %d: %w", offset, lastErr)
}

func (r *telegramReader) chunkOnce(offset int64, limit int64, timeout time.Duration) ([]byte, error) {
	ctx := r.ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(r.ctx, timeout)
		defer cancel()
	}

	res, err := r.client.API().UploadGetFile(ctx, &tg.UploadGetFileRequest{
		Offset:   offset,
		Limit:    int(limit),
		Location: r.location,
	})
	if err != nil {
		return nil, err
	}

	switch result := res.(type) {
	case *tg.UploadFile:
		return result.Bytes, nil
	case *tg.UploadFileCDNRedirect:
		return nil, fmt.Errorf("CDN redirect not supported (redirect to DC %d)", result.DCID)
	default:
		return nil, fmt.Errorf("unexpected response type %T", result)
	}
}

func (r *telegramReader) partStream() func() ([]byte, error) {

	start := r.start
	end := r.end
	offset := start - (start % r.chunkSize)

	firstPartCut := start - offset
	lastPartCut := (end % r.chunkSize) + 1
	partCount := int((end - offset + r.chunkSize) / r.chunkSize)
	currentPart := 1

	readData := func() ([]byte, error) {
		if currentPart > partCount {
			return make([]byte, 0), nil
		}
		res, err := r.chunk(offset, r.chunkSize)
		if err != nil {
			r.log.Error("Failed to read chunk",
				zap.Int("currentPart", currentPart),
				zap.Int("partCount", partCount),
				zap.Int64("offset", offset),
				zap.Error(err))
			return nil, fmt.Errorf("failed to read part %d/%d: %w", currentPart, partCount, err)
		}
		if len(res) == 0 {
			return res, nil
		} else if partCount == 1 {
			res = res[firstPartCut:lastPartCut]
		} else if currentPart == 1 {
			res = res[firstPartCut:]
		} else if currentPart == partCount {
			res = res[:lastPartCut]
		}

		currentPart++
		offset += r.chunkSize
		r.log.Sugar().Debugf("Part %d/%d", currentPart, partCount)
		return res, nil
	}
	return readData
}
