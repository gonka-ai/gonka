package observability

type (
	tracerID string
	spanID   string
)

type tracerNames struct {
	Server tracerID
	Host   tracerID
}

type spanNames struct {
	Request       spanID
	Inference     spanID
	MLNode        spanID
	MLNodeAcquire spanID
	MLNodeRelease spanID
	Validation    spanID
}

var tracerName = tracerNames{
	Server: "devshardd.server",
	Host:   "devshardd.host",
}

var spanName = spanNames{
	Request:       "devshardd.request",
	Inference:     "devshardd.inference",
	MLNode:        "devshardd.mlnode.chat.completions",
	MLNodeAcquire: "devshardd.mlnode.acquire",
	MLNodeRelease: "devshardd.mlnode.release",
	Validation:    "devshardd.validation",
}
