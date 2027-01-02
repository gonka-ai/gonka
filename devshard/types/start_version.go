package types

import "strings"

func StartProtocolVersion(diffs []Diff) string {
	for _, diff := range diffs {
		for _, tx := range diff.Txs {
			if tx == nil {
				continue
			}
			if start := tx.GetStartInference(); start != nil {
				if v := strings.TrimSpace(start.GetProtocolVersion()); v != "" {
					return v
				}
			}
		}
	}
	return ""
}
