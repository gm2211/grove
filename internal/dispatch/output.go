package dispatch

// WithoutOutput removes output and free-form runtime diagnostics, including records
// persisted by earlier versions. Requests are inputs, not execution output.
func WithoutOutput(job Job) Job {
	job.Artifacts = nil
	job.Meta = nil
	job.FailureReason = nil
	job.PendingReason = ""
	// Health monitoring needs typed placement/outcome records. Clone the slice
	// before clearing free-form reasons so neither cached nor persisted state changes.
	job.Attempts = append([]Attempt(nil), job.Attempts...)
	for i := range job.Attempts {
		job.Attempts[i].Reason = ""
		switch job.Attempts[i].Outcome {
		case AttemptRunning, AttemptExited, AttemptLost, AttemptSetup, AttemptCanceled, AttemptEvicted:
		default:
			job.Attempts[i].Outcome = ""
		}
	}
	job.Evictions = append([]Eviction(nil), job.Evictions...)
	for i := range job.Evictions {
		job.Evictions[i].Reason = ""
	}
	if job.Fallback != nil {
		fallback := *job.Fallback
		fallback.Reason = ""
		job.Fallback = &fallback
	}
	job.Signal = nil
	job.Request = withRedactedCredentials(withRedactedEnv(job.Request))
	return job
}
