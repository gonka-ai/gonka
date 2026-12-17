package loadtest

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

func (r runReport) renderMoneyEvidence(out *strings.Builder) {
	if len(r.money) == 0 {
		return
	}
	out.WriteString("\n## Dispute and Finish evidence\n")
	for _, name := range slices.Sorted(maps.Keys(r.money)) {
		table := r.money[name]
		if len(table.Rows) == 0 && len(table.Counts) == 0 {
			continue
		}
		fmt.Fprintf(out, "\n### %s\n\n", name)
		for _, label := range slices.Sorted(maps.Keys(table.Counts)) {
			fmt.Fprintf(out, "- %s: %d\n", strings.ReplaceAll(label, "_", " "), table.Counts[label])
		}
		if len(table.Rows) == 0 {
			continue
		}
		out.WriteString("\n| escrow/nonce | request | fault | reason | outcome | initial deposit or Finish charge | expected refund | slot payouts | escrow fees | escrow balance |\n| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
		for _, row := range table.Rows {
			writeReportRow(out, row.Key, row.Request, row.Fault, row.Reason, row.Outcome, moneyValue(row.Amount), moneyValue(row.Refund), moneyValue(row.Paid), moneyValue(row.Fees), moneyValue(row.Balance))
		}
	}
}

func moneyValue(value *uint64) string {
	if value == nil {
		return "—"
	}
	return fmt.Sprint(*value)
}
