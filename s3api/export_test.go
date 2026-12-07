package s3api

import "time"

// SetFeedBackoff shortens change feed retries in tests.
func SetFeedBackoff(d time.Duration) { feedBackoff = d }
