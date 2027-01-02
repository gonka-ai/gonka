package loadtest

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"
)

const (
	knownBugXPassRuns = 5
	checkHistoryFile  = "check-history.json"
	repeatRuns        = 5
)

var repeatJudged = map[string]bool{"invariants.no-nonce-left-pending.max_pending_age": true}

type historyKey struct {
	Scenario string `json:"scenario"`
}

type historyRun struct {
	Run     string    `json:"run"`
	Started time.Time `json:"started"`
	Status  string    `json:"status"`
}

type checkHistory struct {
	Checks map[string][]historyRun `json:"checks"`
}

func defaultCheckHistory(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	return filepath.Join(filepath.Dir(dir), checkHistoryFile)
}

// See devshard/docs/testenv.md#verdicts-across-runs.
func recordCheckHistory(path string, key historyKey, run string, started time.Time, checks []AssertionResult) ([]AssertionResult, error) {
	history := checkHistory{Checks: map[string][]historyRun{}}
	body, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return checks, err
	default:
		if err := json.Unmarshal(body, &history); err != nil {
			return checks, fmt.Errorf("%s: %w", path, err)
		}
		if history.Checks == nil {
			history.Checks = map[string][]historyRun{}
		}
	}
	marked := append([]AssertionResult(nil), checks...)
	changed := false
	for i, check := range marked {
		status := check.Status
		switch {
		case status == "XPASS" || status == "XFAIL":
		case status == "" && repeatJudged[check.Name] && check.Passed:
			status = statusPass
		case status == "" && repeatJudged[check.Name]:
			status = "FAIL"
		default:
			continue
		}
		name := key.Scenario + "|" + check.Name
		runs := slices.DeleteFunc(slices.Clone(history.Checks[name]), func(r historyRun) bool { return r.Started.Equal(started) })
		runs = append(runs, historyRun{Run: run, Started: started, Status: status})
		sort.Slice(runs, func(a, b int) bool { return runs[a].Started.Before(runs[b].Started) })
		history.Checks[name], changed = runs, true
		if status == "FAIL" && check.fixOnRepeat {
			marked[i] = judgeRepeat(check, runs, started)
		}
		if status != "XPASS" {
			continue
		}
		inARow := 0
		for j := len(runs) - 1; j >= 0; j-- {
			if runs[j].Started.After(started) {
				continue
			}
			if runs[j].Status != "XPASS" {
				break
			}
			inARow++
		}
		if inARow >= knownBugXPassRuns {
			marked[i].Details = fmt.Sprintf("%s; XPASS %d runs in a row: drop the marker", check.Details, inARow)
		} else {
			marked[i].Details = fmt.Sprintf("%s; XPASS %d runs in a row of the %d needed to drop the marker", check.Details, inARow, knownBugXPassRuns)
		}
	}
	if !changed {
		return marked, nil
	}
	body, err = json.MarshalIndent(history, "", "  ")
	if err != nil {
		return checks, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(body, '\n'), 0o644); err != nil {
		return checks, err
	}
	return marked, os.Rename(tmp, path)
}

func judgeRepeat(check AssertionResult, runs []historyRun, started time.Time) AssertionResult {
	before := 0
	for j := len(runs) - 1; j >= 0 && before < repeatRuns-1; j-- {
		if !runs[j].Started.Before(started) {
			continue
		}
		before++
		if runs[j].Status == "FAIL" {
			check.Details = fmt.Sprintf("%s; repeats %s within the last %d runs", check.Details, runs[j].Run, repeatRuns)
			return check
		}
	}
	check.Passed = true
	check.Details = fmt.Sprintf("%s; FIX only if it repeats: no record over the bound in the %d runs before", check.Details, repeatRuns-1)
	return check
}
