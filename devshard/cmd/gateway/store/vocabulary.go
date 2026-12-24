package store

// Role is what an escrow is for in the rotation, as a row stores it.
type Role string

const (
	RoleUnset   Role = ""
	RoleTemp    Role = "temp"
	RoleRegular Role = "regular"
	RoleReserve Role = "reserve"
)

// VideoStatus is how far a generated video is, as a row stores it and a client reads it.
type VideoStatus string

const (
	VideoQueued     VideoStatus = "queued"
	VideoInProgress VideoStatus = "in_progress"
	VideoCompleted  VideoStatus = "completed"
	VideoFailed     VideoStatus = "failed"
)

// VideoFailure is why a video was not made, as a row stores it and a client reads it.
type VideoFailure string

const (
	VideoFailureNone           VideoFailure = ""
	VideoFailureRequestRefused VideoFailure = "request_refused"
	VideoFailureHostBusy       VideoFailure = "host_busy"
	VideoFailureGeneration     VideoFailure = "generation_failed"
	VideoFailureTimedOut       VideoFailure = "timed_out"
	VideoFailureHostSilent     VideoFailure = "host_unavailable"
	VideoFailureInterrupted    VideoFailure = "interrupted"
)
