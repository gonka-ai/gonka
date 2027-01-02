package heightsync

import (
	"errors"
	"fmt"

	"devshard/types"
)

func (f *FloorIndex) ToProto() *types.FloorIndexProto {
	if f == nil {
		return nil
	}
	entries := make([]*types.FloorIndexEntryProto, len(f.entries))
	for i, e := range f.entries {
		entries[i] = &types.FloorIndexEntryProto{
			Nonce:  e.nonce,
			Height: e.height,
			Hash:   append([]byte(nil), e.hash...),
			Author: e.author,
			TimeMs: e.timeMs,
		}
	}
	return &types.FloorIndexProto{
		Entries:   entries,
		Truncated: f.truncated,
	}
}

var ErrFloorBlobInvalid = errors.New("height-sync floor blob invalid")

// See devshard/docs/height-sync-implementation.md#a-restored-floor-is-validated-before-use.
func FloorIndexFromProto(cfg FloorConfig, p *types.FloorIndexProto) (*FloorIndex, error) {
	if p == nil {
		return nil, nil
	}
	f := NewFloorIndexWith(cfg)
	if len(p.Entries) > 0 {
		f.entries = make([]floorEntry, 0, len(p.Entries))
		for i, e := range p.Entries {
			if e == nil {
				return nil, fmt.Errorf("%w: entry %d is missing", ErrFloorBlobInvalid, i)
			}
			if e.Height == 0 || !StampPresent(e.Hash) {
				return nil, fmt.Errorf("%w: entry %d has no reference height", ErrFloorBlobInvalid, i)
			}
			if n := len(f.entries); n > 0 {
				prev := f.entries[n-1]
				if e.Nonce <= prev.nonce {
					return nil, fmt.Errorf("%w: entry %d nonce %d follows %d",
						ErrFloorBlobInvalid, i, e.Nonce, prev.nonce)
				}
				if e.Height <= prev.height {
					return nil, fmt.Errorf("%w: entry %d height %d follows %d",
						ErrFloorBlobInvalid, i, e.Height, prev.height)
				}
			}
			f.entries = append(f.entries, floorEntry{
				nonce:  e.Nonce,
				height: e.Height,
				hash:   append([]byte(nil), e.Hash...),
				author: e.Author,
				timeMs: e.TimeMs,
			})
		}
	}
	f.truncated = p.Truncated
	return f, nil
}
