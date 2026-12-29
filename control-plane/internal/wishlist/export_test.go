package wishlist

import "time"

// SetNowForTest swaps the Worker's clock in the package's external tests, keeping NewWorker's
// signature intact.
func (w *Worker) SetNowForTest(fn func() time.Time) {
	w.now = fn
}

// OtherVerCountForTest returns how many other version entries the Worker holds in memory, to
// check the pruning at the start of Sweep.
func (w *Worker) OtherVerCountForTest() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, m := range w.otherVer {
		n += len(m)
	}
	return n
}

// QueueLenForTest returns how many immediate check requests are in the queue now, to check the
// drop of a repeated id and of a full queue without starting Run (which would consume them).
func (w *Worker) QueueLenForTest() int { return len(w.queue) }

// QueueCapForTest returns the cap of the immediate check queue, so the test fills it to the
// real limit instead of repeating the number in its body.
func QueueCapForTest() int { return queueCap }

// RedactForTest exposes the credential cut of messages (last_detail, log, notification) to the
// external tests, to check the text without going through the database.
func RedactForTest(msg string) string { return redactText(msg) }

// SanitizeTrackerErrorForTest exposes the sanitizing of tracker errors to the external tests:
// unit3d already cleans its own errors, so only calling the function directly can require it
// to also clean another adapter's raw error.
func SanitizeTrackerErrorForTest(err error, secrets ...string) error {
	return sanitizeTrackerError(err, secrets...)
}
