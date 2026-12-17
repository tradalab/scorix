package identity

// Metric names identity and the auth module report through observe.Metrics.
const (
	MetricSignIns         = "scorix.auth.signins"
	MetricThrottleHits    = "scorix.auth.throttle.hits"
	MetricEventsDropped   = "scorix.auth.events.dropped"
	MetricOutboxBacklog   = "scorix.auth.outbox.backlog"
	MetricOutboxDead      = "scorix.auth.outbox.dead"
	MetricSessionsRevoked = "scorix.auth.sessions.revoked"
)
