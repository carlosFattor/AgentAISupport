package health

// Thresholds of the rules. They are starting points, kept in one place.
const (
	// minRequests is the volume below which a rate says nothing.
	minRequests = 50
	// A failure rate at or above these makes a signal degraded or unhealthy.
	failureRateDegraded  = 0.01
	failureRateUnhealthy = 0.05
	// latencyRegression is how many times the baseline p95 counts as a slowdown.
	latencyRegression = 2.0
	// errorCountDegraded is how many failed spans or error logs in the window
	// make a signal degraded.
	errorCountDegraded = 10
)

// failureRateStatus applies the failure-rate thresholds. enough is false when
// the volume is too low to judge.
func failureRateStatus(total, failed float64) (status SignalStatus, enough bool) {
	if total < minRequests {
		return SignalUnknown, false
	}
	rate := failed / total
	switch {
	case rate >= failureRateUnhealthy:
		return SignalUnhealthy, true
	case rate >= failureRateDegraded:
		return SignalDegraded, true
	default:
		return SignalHealthy, true
	}
}

func rank(s SignalStatus) int {
	switch s {
	case SignalUnhealthy:
		return 3
	case SignalDegraded:
		return 2
	case SignalHealthy:
		return 1
	}
	return 0
}

// decide combines the signals: the overall status is the worst one, so no
// signal can hide behind a good average. Without a trustworthy reading of the
// request volume the answer is unknown, never healthy.
func decide(signals []Signal) (status Status, drivenBy, reason string) {
	var worst *Signal
	for i := range signals {
		if rank(signals[i].Status) > 0 && (worst == nil || rank(signals[i].Status) > rank(worst.Status)) {
			worst = &signals[i]
		}
	}
	if worst != nil && rank(worst.Status) >= rank(SignalDegraded) {
		return Status(worst.Status), worst.Name, worst.Reason
	}

	// Healthy needs the two signals that say "the application is serving
	// requests and nothing is known to be broken". Missing either is missing
	// data, never health.
	for _, s := range signals {
		if (s.Name == signalFailureRate || s.Name == signalProblems || s.Name == signalScope) && s.Status != SignalHealthy {
			return StatusUnknown, s.Name, s.Reason
		}
	}
	for _, name := range []string{signalFailureRate, signalProblems} {
		if !hasSignal(signals, name) {
			return StatusUnknown, name, "the signal was not read"
		}
	}
	return StatusHealthy, "", "every signal that could be read is within its thresholds"
}

func hasSignal(signals []Signal, name string) bool {
	for _, s := range signals {
		if s.Name == name {
			return true
		}
	}
	return false
}
