package modalities

// The kinds of content a model takes or gives, as the model list names them.
const (
	Text  = "text"
	Image = "image"
	Video = "video"
	Audio = "audio"
	File  = "file"
)

// Policy is whether a model's requests may carry one kind of media, or ask for it.
type Policy string

const (
	Allow  Policy = "allow"
	Reject Policy = "reject"
)

// The names a content part, its file and its format go by in a body, and how the file's URL is written. See README.md, "Parts".
const (
	partTypeImage = "image_url"
	partTypeVideo = "video_url"
	partTypeAudio = "input_audio"
	partTypeFile  = "file"
	fileDataField = "file_data"

	audioFormatWAV = "wav"
	audioFormatMP3 = "mp3"

	dataURLScheme       = "data:"
	dataURLBase64Marker = ";base64,"
	encodedFileURL      = `"url":"` + dataURLScheme
	encodedAudio        = `"` + partTypeAudio + `":{"data":"`
)

var (
	imageDetails = map[string]struct{}{"auto": {}, "low": {}, "high": {}}

	imageMediaTypes = []string{"image/png", "image/jpeg", "image/jpg", "image/webp", "image/gif"}
	videoMediaTypes = []string{"video/mp4", "video/webm"}
)
