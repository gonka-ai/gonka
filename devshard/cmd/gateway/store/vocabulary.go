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
	VideoFailureGeneration     VideoFailure = "generation_failed"
	VideoFailureHostSilent     VideoFailure = "host_unavailable"
	VideoFailureInterrupted    VideoFailure = "interrupted"
)

// OnDemandState is where an on-demand validation stands, as a row stores it and a caller reads it. See ../ondemand/README.md, "States".
type OnDemandState string

const (
	OnDemandWaiting             OnDemandState = "waiting"
	OnDemandValid               OnDemandState = "valid"
	OnDemandVoteOpen            OnDemandState = "vote_open"
	OnDemandInvalidated         OnDemandState = "invalidated"
	OnDemandValidatedByVote     OnDemandState = "validated_by_vote"
	OnDemandVoteUnresolved      OnDemandState = "vote_unresolved"
	OnDemandNoHostCouldValidate OnDemandState = "no_host_could_validate"
	OnDemandNoResult            OnDemandState = "no_result"
	OnDemandNotValidated        OnDemandState = "not_validated"
)

// OnDemandNote is why an on-demand validation waits or was not made, as a row stores it and a caller reads it.
type OnDemandNote string

const (
	OnDemandNoteNone                OnDemandNote = ""
	OnDemandNoteTooLate             OnDemandNote = "too_late"
	OnDemandNoteNotFinished         OnDemandNote = "not_finished"
	OnDemandNoteExecutorUnreachable OnDemandNote = "executor_unreachable"
	OnDemandNoteEscrowClosed        OnDemandNote = "escrow_closed"
)
