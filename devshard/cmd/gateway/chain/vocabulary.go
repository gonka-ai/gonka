package chain

const noParticipant = ""

// PoCActivity is what the observer found out about proof of compute around one request.
type PoCActivity uint8

const (
	PoCActivityUnknown PoCActivity = iota
	PoCGenerationStarted
	PoCParticipantChallenged
	PoCActivityNone
)
