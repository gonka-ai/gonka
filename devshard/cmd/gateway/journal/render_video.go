package journal

import (
	"devshard/cmd/gateway/internal/logkey"
	"devshard/cmd/gateway/store"
	"devshard/cmd/gateway/videos"
)

const videoFieldSlots = 16

// VideoFinished writes how a generated video ended. See ../videos/README.md.
func (j *Journal) VideoFinished(result videos.Result) {
	j.emitLine(KindVideoFinished, func(lines logSink) { renderVideoFinished(lines, result) })
}

func renderVideoFinished(lines logSink, result videos.Result) {
	fields := make([]any, 0, videoFieldSlots)
	fields = append(fields,
		logkey.Request, result.ID, logkey.Escrow, result.Escrow, logkey.Nonce, result.Nonce,
		logkey.Host, logkey.ShortHost(result.Participant), logkey.Model, result.Model,
		logkey.DurationMS, result.Total.Milliseconds())
	if result.Status == store.VideoCompleted {
		lines.Info("video generated", append(fields, logkey.OutputTokens, result.Tokens)...)
		return
	}
	fields = append(fields, logkey.Reason, string(result.Failure))
	if result.Err != nil {
		fields = append(fields, logkey.Error, loggedError(result.Err))
	}
	lines.Warn("video not generated", fields...)
}
