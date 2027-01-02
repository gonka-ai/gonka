# profiling

Optional mutex and block contention sampling for `devshardd`, enabled with `DEVSHARD_ENABLE_CONTENTION_PROFILES=true`, which the load-test compose files pass through. It is opt-in because the samplers add measurable overhead to performance runs, and the sampling rate is light enough for diagnostic runs while still exposing hotspots in pprof.
