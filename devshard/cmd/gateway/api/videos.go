package api

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/modalities"
	"devshard/cmd/gateway/store"
	"devshard/cmd/gateway/videos"
)

// How large a client's order and a host's file may be; a host keeps no file over maxVideoBytes.
const (
	videoIngestLimit = 64 << 10
	maxVideoBytes    = 512 << 20
)

// Videos has hosts make videos and finds them again; *videos.Service satisfies it.
type Videos interface {
	Create(ctx context.Context, order videos.Order) (store.VideoRecord, error)
	Find(ctx context.Context, id string) (store.VideoRecord, bool, error)
	Refusal(ctx context.Context, video store.VideoRecord) (string, bool)
	Content(ctx context.Context, video store.VideoRecord, byteRange string) (*http.Response, error)
	Delete(ctx context.Context, video store.VideoRecord) error
}

type videoView struct {
	ID        string       `json:"id"`
	Object    string       `json:"object"`
	Model     string       `json:"model"`
	Status    string       `json:"status"`
	Progress  int          `json:"progress"`
	CreatedAt int64        `json:"created_at"`
	Size      string       `json:"size"`
	Seconds   string       `json:"seconds"`
	FPS       uint64       `json:"fps"`
	Error     *errorDetail `json:"error"`
}

type deletedVideoView struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Deleted bool   `json:"deleted"`
}

func (s *Server) handleVideos(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodPost) {
		return
	}
	configuration := s.config.Load()
	identity := s.resolveCredentials(r)
	id := videoIDPrefix + s.requestIDs()
	refuse := s.refusalWriterFor(id, identity)
	w.Header().Set(RequestIDHeader, id)
	if !reachesAnyModel(configuration, identity) {
		refuse.write(w, &AccessDeniedError{Message: "no model is open to this request's credentials"})
		return
	}
	share := s.requestBodies.forCaller(identity.caller(), bodyShareLimit(configuration, identity)).withReservedTail(configuration.Limits.ReservedBufferedRequestBytes).asAdmin(identity.admin)
	body, err := readBody(w, r, videoIngestLimit, share)
	if err != nil {
		refuse.write(w, err)
		return
	}
	asked, err := videos.ParseRequest(body)
	share.release(int64(len(body)))
	if err != nil {
		refuse.write(w, filters.Reject("%s", err))
		return
	}
	refuse = refuse.forModel(asked.Model)
	order := videos.Order{ID: id, Caller: identity.caller(), Anonymous: identity.caller() == callerAnonymous, Request: asked}
	if order.MaxPerHost, err = s.admitVideo(configuration, asked, identity); err != nil {
		refuse.write(w, err)
		return
	}
	video, err := s.videos.Create(r.Context(), order)
	if err != nil {
		refuse.write(w, err)
		return
	}
	w.Header().Set(RequestIDHeader, video.ID)
	writeJSON(w, http.StatusOK, s.viewOfVideo(r.Context(), video))
}

func (s *Server) admitVideo(configuration *config.Config, asked videos.Request, identity credentials) (maxPerHost int, err error) {
	if err := authorizeModel(configuration, asked.Model, identity); err != nil {
		return 0, err
	}
	if err := s.routableModel(configuration, asked.Model); err != nil {
		return 0, err
	}
	settings := s.modelFilters.Profiles().For(asked.Model).ModalitySettings().VideoGeneration
	if settings.Policy != modalities.Allow {
		return 0, filters.Reject("model %q does not generate videos", asked.Model)
	}
	if err := asked.CheckAgainst(settings); err != nil {
		return 0, filters.Reject("model %q does not make this video: %s", asked.Model, err)
	}
	if tokens := asked.Tokens(); tokens > settings.MaxTokens {
		return 0, filters.Reject("this video costs %d tokens and model %q makes videos of at most %d: ask for a smaller size, fewer seconds or fewer fps", tokens, asked.Model, settings.MaxTokens)
	}
	return settings.MaxPerHost, admission(s.snapshots.Snapshot(), configuration.Modes, s.now(), configuration.Chain.SnapshotMaxAgeSeconds)
}

func (s *Server) handleVideo(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodGet, http.MethodHead, http.MethodDelete) {
		return
	}
	video, found := s.callersVideo(w, r)
	if !found {
		return
	}
	if r.Method != http.MethodDelete {
		writeJSON(w, http.StatusOK, s.viewOfVideo(r.Context(), video))
		return
	}
	if err := s.videos.Delete(r.Context(), video); err != nil {
		s.writeErrorFor(w, err)
		return
	}
	writeJSON(w, http.StatusOK, deletedVideoView{ID: video.ID, Object: videoObjectDeleted, Deleted: true})
}

// handleVideoContent passes the host's file on as it arrives, always labelled as a video: a host must not get a page of its own onto this origin.
func (s *Server) handleVideoContent(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	video, found := s.callersVideo(w, r)
	if !found {
		return
	}
	if video.Status != store.VideoCompleted {
		writeError(w, http.StatusConflict, "the video has no file: its status is "+string(video.Status))
		return
	}
	answer, err := s.videos.Content(r.Context(), video, r.Header.Get(rangeHeader))
	if err != nil {
		s.writeErrorFor(w, err)
		return
	}
	defer func() { _ = answer.Body.Close() }()
	if contentRange := answer.Header.Get(contentRangeHeader); contentRange != "" {
		w.Header().Set(contentRangeHeader, contentRange)
	}
	if answer.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		writeError(w, answer.StatusCode, "the video has no such range of bytes")
		return
	}
	if answer.ContentLength < 0 || answer.ContentLength > maxVideoBytes {
		writeError(w, http.StatusBadGateway, "the host's answer is not a video file")
		return
	}
	w.Header().Set("Content-Type", contentTypeVideo)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Length", strconv.FormatInt(answer.ContentLength, 10))
	w.WriteHeader(answer.StatusCode)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, answer.Body)
	}
}

// callersVideo answers 404 for another caller's video too, so an id tells nothing to who does not own it.
func (s *Server) callersVideo(w http.ResponseWriter, r *http.Request) (store.VideoRecord, bool) {
	video, found, err := s.videos.Find(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeErrorFor(w, err)
		return store.VideoRecord{}, false
	}
	identity := s.resolveCredentials(r)
	if !found || (!identity.admin && identity.caller() != video.Caller) {
		writeError(w, http.StatusNotFound, "no such video")
		return store.VideoRecord{}, false
	}
	return video, true
}

func (s *Server) viewOfVideo(ctx context.Context, video store.VideoRecord) videoView {
	view := videoView{
		ID: video.ID, Object: videoObject, Model: video.Model, Status: string(video.Status), Progress: video.Progress, CreatedAt: video.CreatedAt.Unix(),
		Size: fmt.Sprintf("%dx%d", video.Width, video.Height), Seconds: strconv.FormatUint(video.Seconds, 10), FPS: video.FPS,
	}
	if video.Status != store.VideoFailed {
		return view
	}
	view.Error = &errorDetail{Code: string(video.Failure), Message: cmp.Or(videoFailureMessages[video.Failure], hostFailedMessage)}
	if words, given := s.videos.Refusal(ctx, video); given {
		if excerpt := hostExcerpt(words); excerpt != noHostExcerpt {
			view.Error.Message += hostExcerptSeparator + excerpt
		}
	}
	return view
}
