package registry

import (
	"testing"
	"time"

	"devshard/cmd/gateway/scheduler"
	"devshard/host"
	"devshard/transport"
	"devshard/types"
	"devshard/user"
)

// configuredSession answers SessionConfig. fakeSession must not: indexedFakeSession embeds it
// beside fakeRecordReader, which already has that method, and two promotions hide both.
type configuredSession struct {
	*fakeSession
	config types.SessionConfig
}

func (s configuredSession) SessionConfig() types.SessionConfig { return s.config }

// Test flow:
//  1. Ask Advance to commit a request against a session whose join and sign-every are set, once enabled with no override, once disabled, once with a join above the cap, and once with both session fields zero.
//  2. Read the params PrepareInferenceFn was given.
//  3. Assert the schedule uses the session, a disable stays nil, a high join is clamped, and zero fields take the defaults.
func TestAdvanceAppliesTheSessionChatFrameSchedule(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		enabled  bool
		joinOver uint32
		session  types.SessionConfig
		wantNil  bool
		join     uint32
		sign     uint32
	}{
		{
			name: "session values", enabled: true,
			session: types.SessionConfig{ChatFrameJoin: 7, ChatFrameSignEvery: 11},
			join:    7, sign: 11,
		},
		{
			name: "disabled stays unsigned", enabled: false,
			session: types.SessionConfig{ChatFrameJoin: 7, ChatFrameSignEvery: 11},
			wantNil: true,
		},
		{
			name: "join override is clamped", enabled: true, joinOver: uint32(transport.MaxChatFrameJoin) + 20,
			session: types.SessionConfig{ChatFrameJoin: 7, ChatFrameSignEvery: 11},
			join:    uint32(transport.MaxChatFrameJoin), sign: 11,
		},
		{
			name: "zero session fields take the defaults", enabled: true,
			join: types.DefaultChatFrameJoin, sign: types.DefaultChatFrameSignEvery,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			session := configuredSession{fakeSession: newFakeSession("host-a"), config: testCase.session}
			var got user.InferenceParams
			session.prepare = func(chooser user.ParamsForHost) (*user.PreparedInference, error) {
				params, _, _, err := chooser(user.HostBinding{Nonce: 4, ParticipantKey: "host-a"})
				got = params
				return nil, err
			}
			stream := newNonceStream(session, "qwen", time.Now)
			if _, err := stream.Advance(func(scheduler.HostBinding) scheduler.NonceIntent {
				return scheduler.NonceIntent{Commit: true, Params: user.InferenceParams{
					ChatFramesEnabled:     testCase.enabled,
					ChatFrameJoinOverride: testCase.joinOver,
				}}
			}); err != nil {
				t.Fatalf("Advance: %v", err)
			}
			if testCase.wantNil {
				if got.ChatFrames != nil {
					t.Fatalf("schedule = %+v, want nil", got.ChatFrames)
				}
				return
			}
			want := &host.ChatFrameSchedule{Join: testCase.join, SignEvery: testCase.sign}
			if got.ChatFrames == nil || *got.ChatFrames != *want {
				t.Fatalf("schedule = %+v, want %+v", got.ChatFrames, want)
			}
		})
	}
}
