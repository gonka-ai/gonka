package videos

// recordObject marks the event that carries a video's record in a host's answer to a finished nonce.
const recordObject = "video"

// How a host's own API names a video and a part of its file.
const (
	sessionsPath  = "/sessions/"
	videosPath    = "/videos/"
	contentSuffix = "/content"
	rangeHeader   = "Range"
)
