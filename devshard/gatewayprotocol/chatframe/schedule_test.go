package chatframe

import (
	"testing"

	"devshard/host"
)

// Test flow:
//  1. Build schedules with session values, zeros, a join above the cap, a sign-every above the cap, and a sign-every below the floor.
//  2. Assert Schedule keeps the session values, fills zeros from the defaults, clamps join, and clamps sign-every into 11–4096.
func TestScheduleFillsDefaultsAndClamps(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		join      uint32
		signEvery uint32
		want      host.ChatFrameSchedule
	}{
		{
			name: "session values", join: 7, signEvery: 11,
			want: host.ChatFrameSchedule{Join: 7, SignEvery: 11},
		},
		{
			name: "unset takes the defaults", join: Unset, signEvery: Unset,
			want: host.ChatFrameSchedule{Join: DefaultJoin, SignEvery: DefaultSignEvery},
		},
		{
			name: "join above the cap", join: MaxJoin + 20, signEvery: 11,
			want: host.ChatFrameSchedule{Join: MaxJoin, SignEvery: 11},
		},
		{
			name: "sign-every above the cap", join: 7, signEvery: MaxSignEvery + 1,
			want: host.ChatFrameSchedule{Join: 7, SignEvery: MaxSignEvery},
		},
		{
			name: "sign-every below the floor", join: 7, signEvery: 1,
			want: host.ChatFrameSchedule{Join: 7, SignEvery: MinSignEvery},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			got := Schedule(testCase.join, testCase.signEvery)
			if got != testCase.want {
				t.Fatalf("Schedule(%d, %d) = %+v, want %+v", testCase.join, testCase.signEvery, got, testCase.want)
			}
		})
	}
}
