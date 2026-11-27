package routes

import (
	"EverythingSuckz/fsb/config"
	"EverythingSuckz/fsb/internal/bot"
	"EverythingSuckz/fsb/internal/streamauth"
	"EverythingSuckz/fsb/internal/types"
	"EverythingSuckz/fsb/internal/utils"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gotd/td/tg"
	range_parser "github.com/quantumsheep/range-parser"
	"go.uber.org/zap"
)

// RequestLog tracks information about each request to the /direct endpoint
type RequestLog struct {
	Timestamp  time.Time `json:"timestamp"`
	MessageID  int       `json:"message_id"`
	WorkerID   int       `json:"worker_id"`
	WorkerName string    `json:"worker_name"`
	ClientIP   string    `json:"client_ip"`
	RangeStart int64     `json:"range_start"`
	RangeEnd   int64     `json:"range_end"`
	ChunkSize  int64     `json:"chunk_size"`
	BytesSent  int64     `json:"bytes_sent"`
	FileSize   int64     `json:"file_size"`
	StatusCode int       `json:"status_code"`
	Duration   int64     `json:"duration_ms"`
	UserAgent  string    `json:"user_agent"`
	Referer    string    `json:"referer"`
}

const (
	metadataFetchTimeout = 5 * time.Second
	streamCopyBufferSize = 256 * 1024
)

// Global request log storage (circular buffer for last 300 requests)
var (
	requestLogs     = make([]RequestLog, 0, 300)
	requestLogMutex sync.RWMutex
	streamCopyPool  = sync.Pool{
		New: func() any {
			return make([]byte, streamCopyBufferSize)
		},
	}
)

// AddRequestLog adds a new request log entry, maintaining only the last 300
func AddRequestLog(log RequestLog) {
	requestLogMutex.Lock()
	defer requestLogMutex.Unlock()

	if len(requestLogs) >= 300 {
		// Remove oldest entry
		requestLogs = requestLogs[1:]
	}
	requestLogs = append(requestLogs, log)
}

// GetRequestLogs returns a copy of all request logs
func GetRequestLogs() []RequestLog {
	requestLogMutex.RLock()
	defer requestLogMutex.RUnlock()

	// Return a copy to avoid concurrent access issues
	logs := make([]RequestLog, len(requestLogs))
	copy(logs, requestLogs)
	return logs
}

// LoadDirect registers the direct streaming route
// This route allows streaming files directly from a configured media channel
// using only the message ID, without requiring hash validation or internal database
func (e *allRoutes) LoadDirect(r *Route) {
	directLog := e.log.Named("DirectStream")
	defer directLog.Info("Loaded direct stream route")
	handler := getDirectStreamRoute(directLog, e.streamAuth)
	r.Engine.GET("/direct/:messageID", handler)
	r.Engine.HEAD("/direct/:messageID", handler)
}

// recordFetchHealth updates a worker's health counters based on a metadata
// fetch outcome. A nil error (or a confirmed "message not present") means the
// bot reached the channel fine, so its consecutive-failure streak is cleared.
// A context cancellation (e.g. a race sibling already won) is ignored — it is
// not a health signal. Any other error counts as a real metadata failure and
// deprioritizes the worker in load balancing.
func recordFetchHealth(w *bot.Worker, err error) {
	if err == nil {
		w.RecordFetchSuccess()
		return
	}
	if msg := err.Error(); msg == "message not found in channel" ||
		msg == "message was deleted or is not accessible" {
		w.RecordFetchSuccess()
		return
	}
	if errors.Is(err, context.Canceled) {
		// Cancelled because a faster worker already won the race — not a health
		// signal, but worth counting so idle-but-fine workers aren't invisible.
		w.RecordRaceLost()
		return
	}
	w.RecordFetchFailure()
}

// fetchFileWithRetry attempts to fetch file with timeout and automatic retry using different workers.
// It returns both the file metadata and the worker that produced it so we can stream using
// the same bot account (file_reference is tied to the bot).
func fetchFileWithRetry(
	bgCtx context.Context,
	logger *zap.Logger,
	worker *bot.Worker,
	messageID int,
	channelID int64,
	exclude []int,
) (*types.File, *bot.Worker, error) {
	// keep track of which workers have been tried to avoid immediate reuse
	excludeWorkers := append([]int{}, exclude...)
	excludeWorkers = append(excludeWorkers, worker.ID)

	type result struct {
		file *types.File
		err  error
		w    *bot.Worker
	}

	tryOnce := func(ctx context.Context, w *bot.Worker) result {
		// Mark metadata fetch as active load so worker selection accounts
		// for in-flight pre-stream work under concurrency.
		w.AcquireSlot()
		defer w.ReleaseSlot()

		// Bound each attempt to avoid hanging on a single bot.
		ctx, cancel := context.WithTimeout(ctx, metadataFetchTimeout)
		defer cancel()
		file, err := utils.FileFromMessageAndChannel(ctx, w.Client, channelID, messageID)
		recordFetchHealth(w, err)
		return result{file: file, err: err, w: w}
	}

	res := tryOnce(bgCtx, worker)
	if res.err == nil {
		logger.Debug("File fetched successfully",
			zap.Int("workerID", worker.ID))
		return res.file, worker, nil
	}

	// Hard errors should stop immediately
	if res.err != nil && (res.err.Error() == "message not found in channel" ||
		res.err.Error() == "message was deleted or is not accessible") {
		return nil, nil, res.err
	}

	logger.Warn("Worker failed to fetch file, will retry with another worker",
		zap.Int("workerID", worker.ID),
		zap.Error(res.err))

	maxRetries := 3
	for retry := 0; retry < maxRetries; retry++ {
		fallbackWorker := bot.GetNextWorkerExcluding(excludeWorkers)
		if fallbackWorker == nil {
			logger.Error("No fallback workers available")
			return nil, nil, fmt.Errorf("all workers exhausted")
		}
		excludeWorkers = append(excludeWorkers, fallbackWorker.ID)

		logger.Info("Retrying with fallback worker",
			zap.Int("retry", retry+1),
			zap.Int("fallbackWorkerID", fallbackWorker.ID),
			zap.String("fallbackWorkerUsername", fallbackWorker.Self.Username))

		res = tryOnce(bgCtx, fallbackWorker)
		if res.err == nil {
			logger.Info("File fetched successfully with fallback worker",
				zap.Int("fallbackWorkerID", fallbackWorker.ID),
				zap.Int("retry", retry+1))
			return res.file, fallbackWorker, nil
		}

		if res.err.Error() == "message not found in channel" ||
			res.err.Error() == "message was deleted or is not accessible" {
			return nil, nil, res.err
		}

		logger.Warn("Fallback worker also failed",
			zap.Int("fallbackWorkerID", fallbackWorker.ID),
			zap.Error(res.err))
	}

	return nil, nil, fmt.Errorf("failed to fetch file after %d retries", maxRetries)
}

// fetchFileWithRace spins two workers concurrently and returns the first successful response.
// If only one worker is provided it behaves like a single attempt with retry logic.
func fetchFileWithRace(
	bgCtx context.Context,
	logger *zap.Logger,
	workers []*bot.Worker,
	messageID int,
	channelID int64,
) (*types.File, *bot.Worker, error) {
	if len(workers) == 0 {
		return nil, nil, fmt.Errorf("no workers provided")
	}

	// If there's only one worker, fall back to normal retry logic
	if len(workers) == 1 {
		return fetchFileWithRetry(bgCtx, logger, workers[0], messageID, channelID, nil)
	}

	type result struct {
		file   *types.File
		worker *bot.Worker
		err    error
	}

	ctx, cancel := context.WithCancel(bgCtx)
	defer cancel()

	results := make(chan result, len(workers))
	for _, w := range workers {
		worker := w
		go func() {
			worker.AcquireSlot()
			defer worker.ReleaseSlot()

			attemptCtx, attemptCancel := context.WithTimeout(ctx, metadataFetchTimeout)
			defer attemptCancel()

			file, err := utils.FileFromMessageAndChannel(attemptCtx, worker.Client, channelID, messageID)
			recordFetchHealth(worker, err)
			// Use buffered channel to avoid goroutine leak if caller returns early
			results <- result{file: file, worker: worker, err: err}
		}()
	}

	var firstErr error
	for i := 0; i < len(workers); i++ {
		select {
		case res := <-results:
			if res.err == nil && res.file != nil {
				// cancel other attempts; they will exit because of context cancellation
				cancel()
				logger.Debug("Race winner",
					zap.Int("workerID", res.worker.ID),
					zap.String("workerUsername", res.worker.Self.Username))
				return res.file, res.worker, nil
			}
			if firstErr == nil {
				firstErr = res.err
			}
		case <-ctx.Done():
			// context cancelled because another worker already succeeded
			return nil, nil, ctx.Err()
		}
	}

	if firstErr == nil {
		firstErr = fmt.Errorf("failed to fetch file with any worker")
	}
	return nil, nil, firstErr
}

func getDirectStreamRoute(logger *zap.Logger, authService *streamauth.Service) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		w := ctx.Writer
		r := ctx.Request

		// Check if MEDIA_CHANNEL_ID is configured
		if config.ValueOf.MediaChannelID == 0 {
			logger.Error("MEDIA_CHANNEL_ID not configured")
			ctx.JSON(http.StatusInternalServerError, gin.H{
				"error": "MEDIA_CHANNEL_ID not configured",
			})
			return
		}

		// Parse and validate message ID
		messageIDParam := ctx.Param("messageID")
		messageID, err := strconv.Atoi(messageIDParam)
		if err != nil {
			logger.Warn("Invalid message ID", zap.String("messageID", messageIDParam), zap.Error(err))
			ctx.JSON(http.StatusBadRequest, gin.H{
				"error": "invalid message ID",
			})
			return
		}

		authMethod := "none"
		rangeHeader := r.Header.Get("Range")
		hasRangeHeader := rangeHeader != ""

		// Firebase-only auth flow:
		// 1) Client exchanges Firebase ID token for short-lived stream token.
		// 2) /direct validates this stream session token.
		if authService == nil || !authService.Enabled() {
			logger.Error("Firebase stream auth is disabled; refusing direct stream request",
				zap.Int("messageID", messageID),
				zap.String("clientIP", ctx.ClientIP()))
			ctx.JSON(http.StatusServiceUnavailable, gin.H{
				"error": "stream authentication is not configured",
			})
			return
		}

		sessionToken := extractStreamSessionToken(ctx, authService.CookieName())
		if sessionToken == "" {
			logger.Warn("Direct stream unauthorized: missing stream session token",
				zap.Int("messageID", messageID),
				zap.String("clientIP", ctx.ClientIP()))
			ctx.JSON(http.StatusUnauthorized, gin.H{
				"error": "unauthorized: missing stream session token",
			})
			return
		}

		session, valid := authService.ValidateSession(sessionToken)
		if !valid {
			logger.Warn("Stream session validation failed",
				zap.Int("messageID", messageID),
				zap.String("clientIP", ctx.ClientIP()))
			ctx.JSON(http.StatusUnauthorized, gin.H{
				"error": "unauthorized: invalid or expired stream session",
			})
			return
		}
		authMethod = "firebase_session"

		logger.Debug("Authorized direct stream with Firebase session",
			zap.Int("messageID", messageID),
			zap.String("userID", session.UserID))

		logger.Debug("Direct stream request",
			zap.Int("messageID", messageID),
			zap.Int64("channelID", config.ValueOf.MediaChannelID),
			zap.String("method", r.Method),
			zap.Bool("hasRange", hasRangeHeader),
			zap.String("authMethod", authMethod),
			zap.String("clientIP", ctx.ClientIP()))

		// Race metadata fetch across a configurable number of workers.
		// First successful response wins and is used for streaming.
		raceWorkers := config.ValueOf.DirectRaceWorkers
		if raceWorkers < 1 {
			raceWorkers = 1
		}

		primaryWorker := bot.GetNextWorker()
		if primaryWorker == nil {
			logger.Error("No workers available")
			ctx.JSON(http.StatusServiceUnavailable, gin.H{
				"error": "no workers available",
			})
			return
		}
		workerPool := []*bot.Worker{primaryWorker}
		seenWorkerIDs := []int{primaryWorker.ID}

		for len(workerPool) < raceWorkers {
			nextWorker := bot.GetNextWorkerExcluding(seenWorkerIDs)
			if nextWorker == nil {
				break
			}
			workerPool = append(workerPool, nextWorker)
			seenWorkerIDs = append(seenWorkerIDs, nextWorker.ID)
		}

		logger.Debug("Worker race pool prepared",
			zap.Int("requestedRaceWorkers", raceWorkers),
			zap.Int("selectedRaceWorkers", len(workerPool)))

		// Track this request
		requestStartTime := time.Now()

		// Initialize request log (worker info is filled after winner is known)
		reqLog := RequestLog{
			Timestamp: requestStartTime,
			MessageID: messageID,
			ClientIP:  ctx.ClientIP(),
			UserAgent: ctx.GetHeader("User-Agent"),
			Referer:   ctx.GetHeader("Referer"),
		}

		// Create a background context for Telegram API calls that won't be cancelled
		// when the HTTP client disconnects. This prevents "context canceled" errors
		// during file streaming.
		bgCtx := context.Background()

		// Race two bots (when available) and fall back to remaining pool if both fail
		file, selectedWorker, err := fetchFileWithRace(bgCtx, logger, workerPool, messageID, config.ValueOf.MediaChannelID)
		if err != nil {
			fallbackWorker := bot.GetNextWorkerExcluding(seenWorkerIDs)
			if fallbackWorker != nil {
				seenWorkerIDs = append(seenWorkerIDs, fallbackWorker.ID)
				file, selectedWorker, err = fetchFileWithRetry(bgCtx, logger, fallbackWorker, messageID, config.ValueOf.MediaChannelID, seenWorkerIDs)
			}
		}

		if err != nil {
			logger.Error("Failed to get file from channel after retries",
				zap.Int("messageID", messageID),
				zap.Int64("channelID", config.ValueOf.MediaChannelID),
				zap.Error(err))

			// Check if it's a "not found" type of error
			if err.Error() == "message not found in channel" || err.Error() == "message was deleted or is not accessible" {
				ctx.JSON(http.StatusNotFound, gin.H{
					"error": "message not found or has no media",
				})
				return
			}

			// Other errors are likely Telegram API issues
			ctx.JSON(http.StatusBadGateway, gin.H{
				"error": "failed to fetch file from Telegram",
			})
			return
		}

		// Safety check: ensure we have a worker for streaming
		if selectedWorker == nil {
			logger.Error("No worker selected after fetch")
			ctx.JSON(http.StatusServiceUnavailable, gin.H{
				"error": "no workers available",
			})
			return
		}

		// Now that we know the winning worker, mark the request as active
		selectedWorker.StartRequest()
		reqLog.WorkerID = selectedWorker.ID
		reqLog.WorkerName = selectedWorker.Self.Username

		defer func() {
			// Check if request failed based on HTTP status
			failed := w.Status() >= 400
			selectedWorker.EndRequest(requestStartTime, failed)

			// Complete request log with actual bytes sent
			// Usa o Size() nativo do gin.ResponseWriter que conta bytes escritos
			reqLog.StatusCode = w.Status()
			reqLog.Duration = time.Since(requestStartTime).Milliseconds()
			reqLog.BytesSent = int64(w.Size())
			AddRequestLog(reqLog)

			if reqLog.StatusCode >= http.StatusBadRequest {
				logger.Warn("Direct",
					zap.Int("msgId", reqLog.MessageID),
					zap.Int("status", reqLog.StatusCode),
					zap.Int64("rgst", reqLog.RangeStart),
					zap.Int64("rgEnd", reqLog.RangeEnd),
					zap.Int64("bSent", reqLog.BytesSent),
					zap.Int64("durMs", reqLog.Duration),
					zap.Int("wkID", reqLog.WorkerID),
					zap.String("wkN", reqLog.WorkerName),
					zap.String("auth", authMethod))
			} else if logger.Core().Enabled(zap.DebugLevel) {
				logger.Debug("Direct",
					zap.Int("msgId", reqLog.MessageID),
					zap.Int("status", reqLog.StatusCode),
					zap.Int64("rgst", reqLog.RangeStart),
					zap.Int64("rgEnd", reqLog.RangeEnd),
					zap.Int64("bSent", reqLog.BytesSent),
					zap.Int64("durMs", reqLog.Duration),
					zap.Int("wkID", reqLog.WorkerID),
					zap.String("wkN", reqLog.WorkerName),
					zap.String("auth", authMethod))
			}
		}()

		logger.Debug("Using worker for request",
			zap.Int("workerID", selectedWorker.ID),
			zap.String("workerUsername", selectedWorker.Self.Username),
			zap.Int32("activeRequests", selectedWorker.GetActiveRequests()))

		// Handle photos (which have FileSize 0)
		if file.FileSize == 0 {
			cacheFile := getDirectPhotoCachePath(messageID)
			servedFromCache, cacheErr := serveDirectPhotoFromCache(ctx, cacheFile, file.MimeType, file.FileName)
			if cacheErr != nil {
				logger.Warn("Failed to serve cached direct photo, falling back to Telegram download",
					zap.Int("messageID", messageID),
					zap.String("cacheFile", cacheFile),
					zap.Error(cacheErr))
			}
			if servedFromCache {
				logger.Debug("Direct photo served from local cache",
					zap.Int("messageID", messageID),
					zap.String("cacheFile", cacheFile))
				return
			}

			fileBytes, err := downloadPhotoBytes(bgCtx, selectedWorker.Client.API(), file.Location)
			if err != nil {
				// Check for FILE_REFERENCE_EXPIRED and retry for photos
				if strings.Contains(err.Error(), "FILE_REFERENCE_EXPIRED") {
					logger.Warn("FILE_REFERENCE_EXPIRED for photo, refetching metadata",
						zap.Int("messageID", messageID))

					freshFile, refetchErr := utils.RefetchFileFromMessageAndChannel(bgCtx, selectedWorker.Client, config.ValueOf.MediaChannelID, messageID)
					if refetchErr != nil {
						logger.Error("Failed to refetch photo after FILE_REFERENCE_EXPIRED",
							zap.Int("messageID", messageID),
							zap.Error(refetchErr))
						ctx.JSON(http.StatusInternalServerError, gin.H{
							"error": "photo file reference expired and refetch failed",
						})
						return
					}

					// Retry with fresh file_reference
					file = freshFile
					fileBytes, err = downloadPhotoBytes(bgCtx, selectedWorker.Client.API(), freshFile.Location)
					if err != nil {
						logger.Error("Failed to get photo file after refetch", zap.Error(err))
						ctx.JSON(http.StatusInternalServerError, gin.H{
							"error": "failed to get photo file after refetch",
						})
						return
					}
				} else {
					logger.Error("Failed to get photo file", zap.Error(err))
					ctx.JSON(http.StatusInternalServerError, gin.H{
						"error": "failed to get photo file",
					})
					return
				}
			}

			if err := writeBytesAtomically(cacheFile, fileBytes, 0o644); err != nil {
				logger.Warn("Failed to persist direct photo cache",
					zap.Int("messageID", messageID),
					zap.String("cacheFile", cacheFile),
					zap.Error(err))
			} else {
				logger.Debug("Direct photo cached",
					zap.Int("messageID", messageID),
					zap.String("cacheFile", cacheFile),
					zap.Int("bytes", len(fileBytes)))
			}

			mimeType := file.MimeType
			if mimeType == "" {
				mimeType = "image/jpeg"
			}

			headers := map[string]string{
				"Content-Disposition": fmt.Sprintf("inline; filename=\"%s\"", file.FileName),
			}
			if r.Method == http.MethodHead {
				ctx.Header("Content-Disposition", headers["Content-Disposition"])
				ctx.Header("Content-Type", mimeType)
				ctx.Header("Content-Length", strconv.Itoa(len(fileBytes)))
				ctx.Status(http.StatusOK)
				return
			}

			ctx.DataFromReader(http.StatusOK, int64(len(fileBytes)), mimeType, bytes.NewReader(fileBytes), headers)
			return
		}

		// Handle range requests for video/document streaming
		ctx.Header("Accept-Ranges", "bytes")
		var start, end int64
		if rangeHeader == "" {
			start = 0
			end = file.FileSize - 1
			w.WriteHeader(http.StatusOK)
		} else {
			ranges, err := range_parser.Parse(file.FileSize, r.Header.Get("Range"))
			if err != nil {
				logger.Warn("Failed to parse range header", zap.Error(err))
				ctx.JSON(http.StatusBadRequest, gin.H{
					"error": "invalid range header",
				})
				return
			}
			start = ranges[0].Start
			end = ranges[0].End
			ctx.Header("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, file.FileSize))
			logger.Debug("Content-Range",
				zap.Int64("start", start),
				zap.Int64("end", end),
				zap.Int64("fileSize", file.FileSize))
			w.WriteHeader(http.StatusPartialContent)
		}

		// Update request log with file and range info
		reqLog.FileSize = file.FileSize
		reqLog.RangeStart = start
		reqLog.RangeEnd = end
		reqLog.ChunkSize = end - start + 1

		contentLength := end - start + 1
		mimeType := file.MimeType

		if mimeType == "" {
			mimeType = "application/octet-stream"
		}

		ctx.Header("Content-Type", mimeType)
		ctx.Header("Content-Length", strconv.FormatInt(contentLength, 10))

		disposition := "inline"

		// Allow forced download via query parameter
		if ctx.Query("d") == "true" {
			disposition = "attachment"
		}

		ctx.Header("Content-Disposition", fmt.Sprintf("%s; filename=\"%s\"", disposition, file.FileName))

		// Stream the file content
		if r.Method != "HEAD" {
			lr, err := utils.NewTelegramReader(bgCtx, selectedWorker.Client, file.Location, start, end, contentLength)
			if err != nil {
				logger.Error("Failed to create Telegram reader",
					zap.Int("messageID", messageID),
					zap.Error(err))
				return
			}

			bytesWritten, err := copyStreamWithBuffer(w, lr, contentLength)
			if err != nil {
				// Check if the error is due to client disconnection
				if ctx.Request.Context().Err() != nil {
					// Normal on every player seek/stop — keep it out of the default log.
					logger.Debug("Client disconnected during stream",
						zap.Int("messageID", messageID),
						zap.Int64("bytesWritten", bytesWritten),
						zap.Int64("expectedBytes", contentLength),
						zap.Error(ctx.Request.Context().Err()))
					return
				}

				// Check if it's FILE_REFERENCE_EXPIRED error and retry once
				if err.Error() != "" && strings.Contains(err.Error(), "FILE_REFERENCE_EXPIRED") {
					logger.Warn("FILE_REFERENCE_EXPIRED detected, refetching file metadata and retrying",
						zap.Int("messageID", messageID))

					// Refetch file metadata with fresh file_reference
					freshFile, refetchErr := utils.RefetchFileFromMessageAndChannel(bgCtx, selectedWorker.Client, config.ValueOf.MediaChannelID, messageID)
					if refetchErr != nil {
						logger.Error("Failed to refetch file after FILE_REFERENCE_EXPIRED",
							zap.Int("messageID", messageID),
							zap.Error(refetchErr))
						ctx.JSON(http.StatusInternalServerError, gin.H{
							"error": "file reference expired and refetch failed",
						})
						return
					}

					// Retry streaming with fresh file_reference
					lr2, err2 := utils.NewTelegramReader(bgCtx, selectedWorker.Client, freshFile.Location, start, end, contentLength)
					if err2 != nil {
						logger.Error("Failed to create Telegram reader after refetch",
							zap.Int("messageID", messageID),
							zap.Error(err2))
						return
					}

					bytesWritten2, err2 := copyStreamWithBuffer(w, lr2, contentLength)
					if err2 != nil {
						logger.Error("Error while copying stream after refetch",
							zap.Int("messageID", messageID),
							zap.Int64("bytesWritten", bytesWritten2),
							zap.Int64("expectedBytes", contentLength),
							zap.Error(err2))
						return
					}

					logger.Debug("Direct stream completed successfully after refetch",
						zap.Int("messageID", messageID),
						zap.String("filename", freshFile.FileName),
						zap.Int64("bytesStreamed", bytesWritten2))
					return
				}

				logger.Error("Error while copying stream",
					zap.Int("messageID", messageID),
					zap.Int64("bytesWritten", bytesWritten),
					zap.Int64("expectedBytes", contentLength),
					zap.Error(err))
				return
			}

			logger.Debug("Direct stream completed successfully",
				zap.Int("messageID", messageID),
				zap.String("filename", file.FileName),
				zap.Int64("bytesStreamed", bytesWritten))
		}
	}
}

// copyStreamWithBuffer reduces per-request allocations/syscalls compared to
// io.CopyN default buffering in this hot path.
func copyStreamWithBuffer(dst io.Writer, src io.Reader, n int64) (int64, error) {
	buf, _ := streamCopyPool.Get().([]byte)
	if len(buf) == 0 {
		buf = make([]byte, streamCopyBufferSize)
	}
	defer streamCopyPool.Put(buf)

	written, err := io.CopyBuffer(dst, io.LimitReader(src, n), buf)
	if err != nil {
		return written, err
	}
	if written != n {
		return written, io.ErrUnexpectedEOF
	}
	return written, nil
}

func extractStreamSessionToken(ctx *gin.Context, cookieName string) string {
	queryToken := strings.TrimSpace(ctx.Query("st"))
	if queryToken != "" {
		return queryToken
	}

	headerToken := strings.TrimSpace(ctx.GetHeader("x-stream-token"))
	if headerToken != "" {
		return headerToken
	}

	authHeaderToken := extractBearerToken(ctx.GetHeader("Authorization"))
	if authHeaderToken != "" {
		return authHeaderToken
	}

	if cookieName == "" {
		return ""
	}

	cookieToken, err := ctx.Cookie(cookieName)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(cookieToken)
}

func serveDirectPhotoFromCache(ctx *gin.Context, cacheFile, mimeType, fileName string) (bool, error) {
	cacheInfo, err := os.Stat(cacheFile)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if cacheInfo.IsDir() || cacheInfo.Size() == 0 {
		return false, nil
	}

	cacheHandle, err := os.Open(cacheFile)
	if err != nil {
		return false, err
	}
	defer cacheHandle.Close()

	if mimeType == "" {
		mimeType = "image/jpeg"
	}

	headers := map[string]string{
		"Content-Disposition": fmt.Sprintf("inline; filename=\"%s\"", fileName),
	}

	if ctx.Request.Method == http.MethodHead {
		ctx.Header("Content-Disposition", headers["Content-Disposition"])
		ctx.Header("Content-Type", mimeType)
		ctx.Header("Content-Length", strconv.FormatInt(cacheInfo.Size(), 10))
		ctx.Status(http.StatusOK)
		return true, nil
	}

	ctx.DataFromReader(http.StatusOK, cacheInfo.Size(), mimeType, cacheHandle, headers)
	return true, nil
}

func downloadPhotoBytes(ctx context.Context, api *tg.Client, location tg.InputFileLocationClass) ([]byte, error) {
	const chunkSize = 1024 * 1024

	offset := int64(0)
	photoBytes := make([]byte, 0, chunkSize)

	for {
		res, err := api.UploadGetFile(ctx, &tg.UploadGetFileRequest{
			Location: location,
			Offset:   offset,
			Limit:    chunkSize,
		})
		if err != nil {
			return nil, err
		}

		uploadFile, ok := res.(*tg.UploadFile)
		if !ok {
			return nil, fmt.Errorf("unexpected upload response type: %T", res)
		}

		chunk := uploadFile.GetBytes()
		if len(chunk) == 0 {
			break
		}

		photoBytes = append(photoBytes, chunk...)
		if len(chunk) < chunkSize {
			break
		}

		offset += int64(len(chunk))
	}

	return photoBytes, nil
}
