package loadtest

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"

	"devshard/testenv/config"
	"devshard/testenv/mockopenai"
)

// invariantRun owns the pollers that feed the end-of-run invariants.
type invariantRun struct {
	opts       RunnerConfig
	cfg        *config.File
	scenario   Scenario
	project    string
	compose    string
	gatewayURL string
	apiKey     string
	settings   invariantSettings
	started    time.Time
	pending    *jsonlPoller[PendingSample]
	hostStats  *jsonlPoller[HostStatsSample]
	dapiHosts  *jsonlPoller[DapiHostSample]
	accounting *jsonlPoller[AccountingSnapshot]
	// liveInferences is the last inference list the pending poller read for each escrow; only that poller writes it.
	liveInferences map[string]map[string]DebugInference
	// bindingChecked is set once warnBinding has judged the warm-up sample.
	bindingChecked bool
}

// startInvariantRun starts the pollers right before the workload; started is
// the workload start the event timeline is planned against.
func startInvariantRun(ctx context.Context, opts RunnerConfig, cfg *config.File, project, compose, gatewayURL, statsURL, apiKey string, scenario Scenario, started time.Time) (*invariantRun, error) {
	r := &invariantRun{opts: opts, cfg: cfg, scenario: scenario, project: project, compose: compose, gatewayURL: gatewayURL, apiKey: apiKey, settings: resolveInvariantSettings(scenario), started: started, liveInferences: map[string]map[string]DebugInference{}}
	planned, _, err := planEvents(scenario, cfg)
	if err != nil {
		return nil, err
	}
	out := func(name string) string { return filepath.Join(opts.OutputDir, name) }
	if r.accounting, err = startJSONLPoller(ctx, out("accounting-snapshots.jsonl"), "baseline", atTimes(accountingBoundaries(started, planned, r.settings.Grace, scenario.Duration())), collectAccounting(statsURL)); err != nil {
		return nil, err
	}
	if r.pending, err = startJSONLPoller(ctx, out("pending.jsonl"), "start", everyInterval(pendingPollEvery), collectPending(gatewayURL, apiKey, func(escrowID string, inferences map[string]DebugInference) {
		r.liveInferences[escrowID] = inferences
	})); err != nil {
		r.stop()
		return nil, err
	}
	if r.hostStats, err = startJSONLPoller(ctx, out("host-stats.jsonl"), "start", everyInterval(hostStatsPollEvery), collectHostStats(opts, cfg, project, compose, gatewayURL, apiKey)); err != nil {
		r.stop()
		return nil, err
	}
	collectDapi := collectDapiHosts(fmt.Sprintf("http://127.0.0.1:%d", cfg.MockDapi.HTTPPort))
	warmup := started.Add(r.settings.SteadyAfter)
	bound := boundHosts(scenario)
	if r.dapiHosts, err = startJSONLPoller(ctx, out("dapi-host-stats.jsonl"), "start", everyInterval(dapiHostsPollEvery), func(ctx context.Context, label string) []DapiHostSample {
		samples := collectDapi(ctx, label)
		if hasPoCWindows(scenario.TimelineEvents()) {
			for i := range samples {
				samples[i].MLNodes = map[string]mockopenai.Stats{}
				samples[i].MLErrors = map[string]string{}
				for node, url := range newHTTPMockControl(cfg).mlURLs {
					var stats mockopenai.Stats
					if err := getJSON(ctx, url+"/testenv/stats", "", &stats); err != nil {
						samples[i].MLErrors[node] = err.Error()
					} else {
						samples[i].MLNodes[node] = stats
					}
				}
			}
		}
		r.warnBinding(samples, warmup, bound)
		return samples
	}); err != nil {
		r.stop()
		return nil, err
	}
	return r, nil
}

// stop ends all pollers with a final sample each; it is idempotent.
func (r *invariantRun) stop(finalContexts ...context.Context) {
	if r == nil {
		return
	}
	r.accounting.stop("final", finalContexts...)
	r.pending.stop("final", finalContexts...)
	r.hostStats.stop("final", finalContexts...)
	r.dapiHosts.stop("final", finalContexts...)
}

// warnBinding logs once, loudly, at the first sample after warm-up when the
// ML-node binding is not in effect; faults-fired-and-ml-nodes-bound.host_binding fails the run at the end.
func (r *invariantRun) warnBinding(samples []DapiHostSample, warmup time.Time, bound map[string]bool) {
	if r.bindingChecked || len(bound) == 0 || len(samples) == 0 || samples[0].At.Before(warmup) {
		return
	}
	r.bindingChecked = true
	if problems := bindingProblems(nil, samples[0], bound); len(problems) > 0 {
		log.Printf("loadtest: stage=binding_check result=FAIL ML-node-to-host binding is NOT in effect: %s", strings.Join(problems, "; "))
		return
	}
	log.Printf("loadtest: stage=binding_check result=ok hosts=%d", len(bound))
}

// settlePending polls the pending view every pendingSettlePoll for pendingPostDrain after drain and
// returns when it began; clean_end_state judges the first pendingSettle of these polls.
func (r *invariantRun) settlePending(ctx context.Context) time.Time {
	if r.pending == nil {
		return time.Time{}
	}
	from := time.Now().UTC()
	r.pending.halt()
	log.Printf("loadtest: stage=pending_settle polls=%s for=%s", pendingSettlePoll, pendingPostDrain)
	ticker := time.NewTicker(pendingSettlePoll)
	defer ticker.Stop()
	for deadline := from.Add(pendingPostDrain); time.Now().Before(deadline); {
		r.pending.sample(ctx, "settle")
		select {
		case <-ctx.Done():
			return from
		case <-ticker.C:
		}
	}
	return from
}

// collectEndState runs after drain: it stops the pollers and reads what the invariants need once,
// from the stack and from compose-pre-drain.log at logPath.
func (r *invariantRun) collectEndState(ctx context.Context, rotationModels []string, logPath string) invariantEndState {
	if observesDisputeClosure(r.scenario) {
		r.observeDisputeDrain(ctx)
	}
	settleFrom := r.settlePending(ctx)
	r.stop(ctx)
	end := invariantEndState{PendingSettleFrom: settleFrom, SettlementDisabled: settlementDisabledModels(r.scenario, rotationModels), DidNotCompress: -1}
	if ticks, err := readReconcileTicks(logPath); err != nil {
		log.Printf("loadtest: invariants read versiond reconcile ticks: %v", err)
	} else {
		end.ReconcileTicks = ticks
	}
	var err error
	if end.MetricsBytes, err = completeLinesSize(filepath.Join(r.opts.OutputDir, "metrics.jsonl")); err != nil {
		log.Printf("loadtest: invariants read metrics.jsonl: %v", err)
	}
	if devshards, err := fetchGatewayDevshards(ctx, r.gatewayURL, r.apiKey); err != nil {
		log.Printf("loadtest: invariants gateway devshards: %v", err)
		end.MoneyEnumerationError = err.Error()
	} else {
		end.Devshards = devshards
		end.Inferences = map[string]map[string]DebugInference{}
		for _, d := range devshards {
			inferences, err := fetchDebugInferences(ctx, scopedGatewayURL(r.gatewayURL, d.ID), r.apiKey)
			if err != nil {
				log.Printf("loadtest: invariants inferences for %s: %v", d.ID, err)
				continue
			}
			end.Inferences[d.ID] = inferences
		}
	}
	end.LastLiveInferences = listsNotServed(r.liveInferences, end.Inferences)
	chainURL := fmt.Sprintf("http://127.0.0.1:%d", r.cfg.MockChain.TestenvPort)
	if end.SettleTxs, end.Escrows, err = fetchChainLedger(ctx, chainURL); err != nil {
		end.ChainError = err.Error()
	}
	if ids, err := readEscrowMissing(logPath); err != nil {
		log.Printf("loadtest: invariants read escrow-missing lines: %v", err)
	} else {
		end.EscrowMissing = ids
	}
	if r.cfg.Postgres.Enabled {
		end.LeaseExcluded = leaseExcludedHosts(r.scenario)
		for _, host := range zstdPayloadHosts(r.scenario) {
			log.Printf("loadtest: invariants no-skipped-validation-leases excludes %s: %s", host, end.LeaseExcluded[host])
		}
		if end.Leases, err = queryLeaseCounts(ctx, r.opts.TestenvDir, r.project, r.compose, r.cfg, end.LeaseExcluded); err != nil {
			end.LeasesError = err.Error()
		}
	}
	if count, err := countLogLines(logPath, "did not compress"); err == nil {
		end.DidNotCompress = count
	}
	for _, host := range zstdPayloadHosts(r.scenario) {
		if end.PayloadFiles == nil {
			end.PayloadFiles = map[string]PayloadFileStats{}
		}
		dest := filepath.Join(r.opts.OutputDir, "payload-sample", host)
		end.PayloadFiles[host] = samplePayloadFiles(ctx, r.opts.TestenvDir, r.project, r.compose, host, r.cfg.Versiond.VersionName, dest)
	}
	if usesMoneyChecks(r.scenario) {
		end.Money = r.collectMoneyEnd(ctx, end)
	}
	return end
}

// settlementDisabledModels mirrors the gateway rule: a per-model override
// wins, otherwise the global rotation flag applies.
func settlementDisabledModels(s Scenario, models []string) map[string]bool {
	rotation := s.Gateway.EscrowRotation
	if !rotation.Enabled {
		return map[string]bool{}
	}
	overrides := map[string]*bool{}
	for _, model := range rotation.Models {
		overrides[model.Model] = model.SettlementEnabled
	}
	disabled := map[string]bool{}
	for _, model := range models {
		enabled := rotation.SettlementEnabled
		if override := overrides[model]; override != nil {
			enabled = *override
		}
		if !enabled {
			disabled[model] = true
		}
	}
	return disabled
}
