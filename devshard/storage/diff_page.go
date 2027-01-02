package storage

import (
	"fmt"

	"google.golang.org/protobuf/proto"

	"devshard/types"
)

const (
	DiffPageMaxNonces = 64
	DiffPageMaxBytes  = 8 << 20
)

var ErrDiffPageLimit error = diffPageLimitError{}

type diffPageLimitError struct{}

func (diffPageLimitError) Error() string {
	return fmt.Sprintf(
		"diff range exceeds one page (at most %d nonces and %d bytes)",
		DiffPageMaxNonces, DiffPageMaxBytes,
	)
}

type DiffSize struct {
	Nonce uint64
	Bytes int
}

type DiffReader interface {
	GetDiffs(escrowID string, fromNonce, toNonce uint64) ([]types.DiffRecord, error)
	DiffSizes(escrowID string, fromNonce, toNonce uint64, limit int) ([]DiffSize, error)
}

type DiffGapError struct {
	Expected uint64
	Next     uint64
	To       uint64
}

func (e *DiffGapError) Error() string {
	if e == nil {
		return "diff nonce gap"
	}
	if e.Next == 0 {
		return fmt.Sprintf("missing trailing nonces %d..%d", e.Expected, e.To)
	}
	return fmt.Sprintf("missing nonce %d, next stored nonce is %d", e.Expected, e.Next)
}

// See docs/storage.md, "Reading diffs".
func ReadDiffPages(store DiffReader, escrowID string, from, to uint64, fn func([]types.DiffRecord) error) error {
	for n := from; n <= to; {
		sizes, err := store.DiffSizes(escrowID, n, to, DiffPageMaxNonces)
		if err != nil {
			return fmt.Errorf("get diff sizes: %w", err)
		}
		if len(sizes) == 0 {
			return &DiffGapError{Expected: n, To: to}
		}
		if sizes[0].Nonce != n {
			return &DiffGapError{Expected: n, Next: sizes[0].Nonce, To: to}
		}
		count := packDiffPage(sizes)
		last := sizes[count-1].Nonce
		recs, err := store.GetDiffs(escrowID, n, last)
		if err != nil {
			return fmt.Errorf("get diffs: %w", err)
		}
		page, gap := contiguousDiffs(recs, n, last, to)
		if len(page) > 0 {
			if err := fn(page); err != nil {
				return err
			}
		}
		if gap != nil {
			return gap
		}
		if last == to {
			return nil
		}
		if count < len(sizes) {
			if next := sizes[count].Nonce; next != last+1 {
				return &DiffGapError{Expected: last + 1, Next: next, To: to}
			}
		} else if len(sizes) < DiffPageMaxNonces {
			return &DiffGapError{Expected: last + 1, To: to}
		}
		n = last + 1
	}
	return nil
}

func packDiffPage(sizes []DiffSize) int {
	total := 0
	for i, s := range sizes {
		if i == DiffPageMaxNonces {
			return i
		}
		if i > 0 && (s.Nonce != sizes[i-1].Nonce+1 || total+s.Bytes > DiffPageMaxBytes) {
			return i
		}
		total += s.Bytes
	}
	return len(sizes)
}

func contiguousDiffs(recs []types.DiffRecord, from, last, to uint64) ([]types.DiffRecord, *DiffGapError) {
	expect := from
	for i, rec := range recs {
		if rec.Nonce != expect {
			next := uint64(0)
			if rec.Nonce > expect {
				next = rec.Nonce
			}
			return recs[:i], &DiffGapError{Expected: expect, Next: next, To: to}
		}
		if expect == last {
			return recs[:i+1], nil
		}
		expect++
	}
	return recs, &DiffGapError{Expected: expect, To: to}
}

func diffTxsProtoSize(rec types.DiffRecord) int {
	return proto.Size(&types.DiffContent{Txs: rec.Txs})
}

func LoadBoundedDiffs(store DiffReader, escrowID string, from, to uint64) ([]types.DiffRecord, error) {
	if from > to {
		return nil, nil
	}
	if to-from >= DiffPageMaxNonces {
		return nil, ErrDiffPageLimit
	}
	sizes, err := store.DiffSizes(escrowID, from, to, DiffPageMaxNonces)
	if err != nil {
		return nil, fmt.Errorf("get diff sizes: %w", err)
	}
	if len(sizes) == 0 {
		return nil, nil
	}
	total := 0
	for _, s := range sizes {
		total += s.Bytes
	}
	if len(sizes) > 1 && total > DiffPageMaxBytes {
		return nil, ErrDiffPageLimit
	}
	recs, err := store.GetDiffs(escrowID, sizes[0].Nonce, sizes[len(sizes)-1].Nonce)
	if err != nil {
		return nil, fmt.Errorf("get diffs: %w", err)
	}
	return recs, nil
}
