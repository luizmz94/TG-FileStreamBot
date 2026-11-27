package bot

import (
	"EverythingSuckz/fsb/config"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/celestix/gotgproto"
	"github.com/celestix/gotgproto/sessionMaker"
	"github.com/glebarez/sqlite"
	"github.com/gotd/td/tg"
	"go.uber.org/zap"
)

type WorkerMetrics struct {
	ActiveRequests      int32     // Current active requests
	TotalRequests       int64     // Total requests handled
	FailedRequests      int64     // Total failed requests
	TotalResponseTime   int64     // Total response time in milliseconds
	StartTime           time.Time // When the worker started
	LastRequestTime     time.Time // Last request timestamp
	Last5Times          []int64   // Last 5 response times in milliseconds
	MetadataFailures    int64     // Total metadata/channel-access fetch failures (lifetime)
	ConsecutiveFailures int32     // Consecutive metadata fetch failures; reset on any success
	RacesLost           int64     // Metadata races this worker entered but lost (cancelled by a faster bot)
	LastFailureUnixNano int64     // When the most recent metadata failure happened (0 = never)
}

type Worker struct {
	ID           int
	Client       *gotgproto.Client
	Self         *tg.User
	log          *zap.Logger
	metrics      WorkerMetrics
	metricsMutex sync.RWMutex
	last5Times   []int64 // Circular buffer for last 5 response times
	last5Mutex   sync.Mutex
}

func (w *Worker) String() string {
	return fmt.Sprintf("{Worker (%d|@%s)}", w.ID, w.Self.Username)
}

// AcquireSlot increments the active request counter without affecting totals.
// Useful for short internal operations (e.g. metadata fetch) that should still
// participate in load balancing decisions.
func (w *Worker) AcquireSlot() {
	atomic.AddInt32(&w.metrics.ActiveRequests, 1)
}

// ReleaseSlot decrements the active request counter without recording metrics.
func (w *Worker) ReleaseSlot() {
	atomic.AddInt32(&w.metrics.ActiveRequests, -1)
}

// StartRequest increments the active request counter
func (w *Worker) StartRequest() {
	w.AcquireSlot()
	atomic.AddInt64(&w.metrics.TotalRequests, 1)
	w.metricsMutex.Lock()
	w.metrics.LastRequestTime = time.Now()
	w.metricsMutex.Unlock()
}

// EndRequest decrements the active request counter and records response time
func (w *Worker) EndRequest(startTime time.Time, failed bool) {
	w.ReleaseSlot()

	duration := time.Since(startTime).Milliseconds()
	atomic.AddInt64(&w.metrics.TotalResponseTime, duration)

	// Store in last 5 times buffer
	w.last5Mutex.Lock()
	if w.last5Times == nil {
		w.last5Times = make([]int64, 0, 5)
	}
	if len(w.last5Times) >= 5 {
		// Remove oldest entry
		w.last5Times = w.last5Times[1:]
	}
	w.last5Times = append(w.last5Times, duration)
	w.last5Mutex.Unlock()

	if failed {
		atomic.AddInt64(&w.metrics.FailedRequests, 1)
	}
}

// GetActiveRequests returns the current number of active requests
func (w *Worker) GetActiveRequests() int32 {
	return atomic.LoadInt32(&w.metrics.ActiveRequests)
}

// unhealthyFailureCap bounds how much a degraded worker is penalized so a bot
// that recovers (one success) immediately rejoins normal rotation.
const unhealthyFailureCap = 5

// unhealthyWeight is the load-balancing score penalty per consecutive metadata
// failure (capped). It is large enough to push a failing bot behind healthy
// idle bots, but does NOT hard-exclude it — under load it can still be retried
// and self-heal. This only affects worker *selection*, never the stream path.
const unhealthyWeight = 50000

// unhealthyDecay is how long a failure streak keeps penalizing a worker. Without
// it, a penalized worker is never selected, so it never gets the success that
// would clear the streak — one transient Telegram hiccup (e.g. a -503 Timeout
// hitting many bots at once) could shrink the pool to a couple of bots forever.
// After the decay window the worker rejoins rotation; a real failure
// re-penalizes it immediately.
const unhealthyDecay = 2 * time.Minute

// RecordFetchSuccess clears the consecutive-failure counter after a worker
// successfully reaches the channel (or confirms the message simply isn't there).
func (w *Worker) RecordFetchSuccess() {
	atomic.StoreInt32(&w.metrics.ConsecutiveFailures, 0)
}

// RecordFetchFailure records a metadata/channel-access failure for this worker.
// It increments both the lifetime counter and the consecutive-failure counter
// used to deprioritize the worker in load balancing.
func (w *Worker) RecordFetchFailure() {
	atomic.AddInt64(&w.metrics.MetadataFailures, 1)
	atomic.AddInt32(&w.metrics.ConsecutiveFailures, 1)
	atomic.StoreInt64(&w.metrics.LastFailureUnixNano, time.Now().UnixNano())
}

// effectiveConsecutiveFailures returns the failure streak that still counts,
// i.e. 0 once the last failure is older than unhealthyDecay.
func (w *Worker) effectiveConsecutiveFailures() int32 {
	cf := atomic.LoadInt32(&w.metrics.ConsecutiveFailures)
	if cf <= 0 {
		return 0
	}
	last := atomic.LoadInt64(&w.metrics.LastFailureUnixNano)
	if last != 0 && time.Since(time.Unix(0, last)) > unhealthyDecay {
		return 0
	}
	return cf
}

// GetConsecutiveFailures returns the consecutive metadata-failure count that is
// still in effect (expired streaks report 0).
func (w *Worker) GetConsecutiveFailures() int32 {
	return w.effectiveConsecutiveFailures()
}

// GetMetadataFailures returns the lifetime metadata-failure count.
func (w *Worker) GetMetadataFailures() int64 {
	return atomic.LoadInt64(&w.metrics.MetadataFailures)
}

// RecordRaceLost records that this worker entered a metadata race but a faster
// worker won first (its attempt was cancelled). This is not a failure, but it
// explains workers that stay idle with zero served requests.
func (w *Worker) RecordRaceLost() {
	atomic.AddInt64(&w.metrics.RacesLost, 1)
}

// GetRacesLost returns how many metadata races this worker lost.
func (w *Worker) GetRacesLost() int64 {
	return atomic.LoadInt64(&w.metrics.RacesLost)
}

// unhealthyPenalty returns the load-balancing score penalty for this worker.
func (w *Worker) unhealthyPenalty() float64 {
	cf := w.effectiveConsecutiveFailures()
	if cf <= 0 {
		return 0
	}
	if cf > unhealthyFailureCap {
		cf = unhealthyFailureCap
	}
	return float64(cf) * unhealthyWeight
}

// GetMetrics returns a copy of the current metrics
func (w *Worker) GetMetrics() WorkerMetrics {
	w.metricsMutex.RLock()
	defer w.metricsMutex.RUnlock()

	return WorkerMetrics{
		ActiveRequests:      atomic.LoadInt32(&w.metrics.ActiveRequests),
		TotalRequests:       atomic.LoadInt64(&w.metrics.TotalRequests),
		FailedRequests:      atomic.LoadInt64(&w.metrics.FailedRequests),
		TotalResponseTime:   atomic.LoadInt64(&w.metrics.TotalResponseTime),
		StartTime:           w.metrics.StartTime,
		LastRequestTime:     w.metrics.LastRequestTime,
		MetadataFailures:    atomic.LoadInt64(&w.metrics.MetadataFailures),
		ConsecutiveFailures: w.effectiveConsecutiveFailures(),
		LastFailureUnixNano: atomic.LoadInt64(&w.metrics.LastFailureUnixNano),
		RacesLost:           atomic.LoadInt64(&w.metrics.RacesLost),
	}
}

// GetAverageResponseTime returns average response time of last 5 requests in milliseconds
func (w *Worker) GetAverageResponseTime() float64 {
	w.last5Mutex.Lock()
	defer w.last5Mutex.Unlock()

	if len(w.last5Times) == 0 {
		return 0
	}

	var total int64
	for _, t := range w.last5Times {
		total += t
	}
	return float64(total) / float64(len(w.last5Times))
}

type BotWorkers struct {
	Bots []*Worker
	mut  sync.Mutex
	log  *zap.Logger
}

var Workers *BotWorkers = &BotWorkers{
	log:  nil,
	Bots: make([]*Worker, 0),
}

func (w *BotWorkers) Init(log *zap.Logger) {
	w.log = log.Named("Workers")
}

func (w *BotWorkers) AddDefaultClient(client *gotgproto.Client, self *tg.User) {
	// The default bot gets a stable ID right after the worker tokens.
	botID := len(config.ValueOf.MultiTokens) + 1
	worker := &Worker{
		Client: client,
		ID:     botID,
		Self:   self,
		log:    w.log,
	}
	worker.metrics.StartTime = time.Now()
	w.mut.Lock()
	w.Bots = append(w.Bots, worker)
	w.mut.Unlock()
	w.log.Sugar().Infof("Default bot loaded as Worker #%d: @%s", botID, self.Username)
}

// Add starts a worker for the token at the given index and registers it.
// The token index deterministically maps to both the worker ID (index+1) and
// the session file (worker-{index+1}.session). This prevents the session-file
// <-> token drift that previously let gotgproto resume a stale stored identity,
// producing duplicate bots and unused tokens across restarts.
func (w *BotWorkers) Add(token string, tokenIndex int) (err error) {
	botID := tokenIndex + 1
	client, err := startWorker(w.log, token, botID)
	if err != nil {
		return err
	}
	// Extract bot ID from token for logging (first part before :)
	tokenPrefix := token[:10] + "..."
	w.log.Sugar().Infof("Worker #%d loaded: @%s (token: %s)", botID, client.Self.Username, tokenPrefix)
	worker := &Worker{
		Client: client,
		ID:     botID,
		Self:   client.Self,
		log:    w.log,
	}
	worker.metrics.StartTime = time.Now()
	w.mut.Lock()
	w.Bots = append(w.Bots, worker)
	w.mut.Unlock()
	return nil
}

// GetNextWorker selects the best available worker using intelligent load balancing
// Priority: 1) Least active requests (immediate availability)
//  2. Least total requests (long-term distribution to avoid rate limits)
func GetNextWorker() *Worker {
	Workers.mut.Lock()
	defer Workers.mut.Unlock()

	if len(Workers.Bots) == 0 {
		Workers.log.Error("No workers available")
		return nil
	}

	// Calculate score for each worker (lower is better)
	// Score = (activeRequests * 1000) + (totalRequests / 10)
	// This gives priority to immediate availability while considering long-term usage
	var selectedWorker *Worker
	minScore := float64(999999999)

	for _, worker := range Workers.Bots {
		activeReqs := float64(worker.GetActiveRequests())
		totalReqs := float64(atomic.LoadInt64(&worker.metrics.TotalRequests))

		// Weight: Active requests are 10000x more important than total
		// This ensures free workers are always chosen first
		// But among free workers, distributes based on total usage.
		// Degraded workers (recent metadata failures) get a penalty so they
		// stop being preferred just for having a low total request count.
		score := (activeReqs * 10000) + totalReqs + worker.unhealthyPenalty()

		if score < minScore {
			minScore = score
			selectedWorker = worker
		}
	}

	Workers.log.Sugar().Debugf("Selected worker %d (active: %d, total: %d, score: %.0f)",
		selectedWorker.ID,
		selectedWorker.GetActiveRequests(),
		atomic.LoadInt64(&selectedWorker.metrics.TotalRequests),
		minScore)

	return selectedWorker
}

// GetNextWorkerExcluding selects the least loaded worker excluding the specified worker IDs
// This is useful for retry logic when a worker fails or times out
// Uses the same scoring algorithm as GetNextWorker
func GetNextWorkerExcluding(excludeIDs []int) *Worker {
	Workers.mut.Lock()
	defer Workers.mut.Unlock()

	if len(Workers.Bots) == 0 {
		Workers.log.Error("No workers available")
		return nil
	}

	var selectedWorker *Worker
	minScore := float64(999999999)

	for _, worker := range Workers.Bots {
		// Skip excluded workers
		excluded := false
		for _, excludeID := range excludeIDs {
			if worker.ID == excludeID {
				excluded = true
				break
			}
		}
		if excluded {
			continue
		}

		activeReqs := float64(worker.GetActiveRequests())
		totalReqs := float64(atomic.LoadInt64(&worker.metrics.TotalRequests))
		score := (activeReqs * 10000) + totalReqs + worker.unhealthyPenalty()

		if score < minScore {
			minScore = score
			selectedWorker = worker
		}
	}

	if selectedWorker != nil {
		Workers.log.Sugar().Debugf("Selected fallback worker %d (active: %d, total: %d, score: %.0f)",
			selectedWorker.ID,
			selectedWorker.GetActiveRequests(),
			atomic.LoadInt64(&selectedWorker.metrics.TotalRequests),
			minScore)
	}

	return selectedWorker
}

// GetDefaultWorker returns the default/main bot (first bot in the list)
// This should be used for operations that require channel access
func GetDefaultWorker() *Worker {
	Workers.mut.Lock()
	defer Workers.mut.Unlock()
	if len(Workers.Bots) == 0 {
		Workers.log.Error("No workers available")
		return nil
	}
	return Workers.Bots[0]
}

func StartWorkers(log *zap.Logger) (*BotWorkers, error) {
	Workers.Init(log)

	if len(config.ValueOf.MultiTokens) == 0 {
		Workers.log.Sugar().Info("No worker bot tokens provided, skipping worker initialization")
		return Workers, nil
	}
	Workers.log.Sugar().Info("Starting")
	if config.ValueOf.UseSessionFile {
		Workers.log.Sugar().Info("Using session file for workers")
		newpath := filepath.Join(".", "sessions")
		if err := os.MkdirAll(newpath, os.ModePerm); err != nil {
			Workers.log.Error("Failed to create sessions directory", zap.Error(err))
			return nil, err
		}
	}

	totalBots := len(config.ValueOf.MultiTokens)
	workerStartTimeout := time.Duration(config.ValueOf.WorkerStartTimeoutSeconds) * time.Second
	if workerStartTimeout <= 0 {
		workerStartTimeout = 120 * time.Second
	}

	const maxConcurrent = 3 // max simultaneous connections to Telegram
	const maxRetries = 3    // max retry attempts per worker
	const retryDelay = 5 * time.Second

	// Track which tokens failed so we can retry them
	type workerResult struct {
		index int
		err   error
	}

	startBatch := func(indices []int) []workerResult {
		var wg sync.WaitGroup
		results := make([]workerResult, len(indices))
		sem := make(chan struct{}, maxConcurrent)

		for j, idx := range indices {
			wg.Add(1)
			go func(j, idx int) {
				defer wg.Done()
				sem <- struct{}{}        // acquire semaphore
				defer func() { <-sem }() // release semaphore

				ctx, cancel := context.WithTimeout(context.Background(), workerStartTimeout)
				defer cancel()

				done := make(chan error, 1)
				go func() {
					done <- Workers.Add(config.ValueOf.MultiTokens[idx], idx)
				}()

				select {
				case err := <-done:
					results[j] = workerResult{index: idx, err: err}
				case <-ctx.Done():
					results[j] = workerResult{index: idx, err: fmt.Errorf("timed out after %s", workerStartTimeout)}
				}
			}(j, idx)
		}
		wg.Wait()
		return results
	}

	// Initial attempt: all workers
	allIndices := make([]int, totalBots)
	for i := range allIndices {
		allIndices[i] = i
	}

	var successfulStarts int32
	failedIndices := allIndices

	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			Workers.log.Sugar().Infof("Retrying %d failed workers (attempt %d/%d) after %s delay...",
				len(failedIndices), attempt, maxRetries, retryDelay)
			time.Sleep(retryDelay)
		}

		results := startBatch(failedIndices)

		var newFailed []int
		for _, r := range results {
			if r.err != nil {
				Workers.log.Error("Failed to start worker",
					zap.Int("index", r.index),
					zap.Int("attempt", attempt+1),
					zap.Error(r.err))
				newFailed = append(newFailed, r.index)
			} else {
				atomic.AddInt32(&successfulStarts, 1)
			}
		}

		failedIndices = newFailed
		if len(failedIndices) == 0 {
			break
		}
	}

	if len(failedIndices) > 0 {
		Workers.log.Sugar().Warnf("%d workers failed to start after %d retries: indices %v",
			len(failedIndices), maxRetries, failedIndices)
	}

	Workers.log.Sugar().Infof("Successfully started %d/%d bots", successfulStarts, totalBots)
	return Workers, nil
}

func startWorker(l *zap.Logger, botToken string, index int) (*gotgproto.Client, error) {
	log := l.Named("Worker").Sugar()
	log.Infof("Starting worker with index - %d", index)
	var sessionType sessionMaker.SessionConstructor
	if config.ValueOf.UseSessionFile {
		sessionType = sessionMaker.SqlSession(sqlite.Open(fmt.Sprintf("sessions/worker-%d.session", index)))
	} else {
		sessionType = sessionMaker.SimpleSession()
	}
	client, err := gotgproto.NewClient(
		int(config.ValueOf.ApiID),
		config.ValueOf.ApiHash,
		gotgproto.ClientTypeBot(botToken),
		&gotgproto.ClientOpts{
			Session:          sessionType,
			DisableCopyright: true,
			Middlewares:      GetFloodMiddleware(log.Desugar()),
		},
	)
	if err != nil {
		return nil, err
	}
	return client, nil
}
