package api

import (
	"errors"
	"net/http"
	"testing"

	"devshard/cmd/gateway/config"
)

// Test flow:
//  1. Give a budget of 400 bytes, a per-caller share of 200 and a reserved tail of 200, and read two 100 byte bodies for caller a and one for caller b.
//  2. Read a second 100 byte body for b and assert it is refused with `ErrRequestBodiesFull`, since a caller already holding a body stops short of the tail.
//  3. Read 100 bytes for a caller c holding nothing and assert it fits, filling the budget, then read 100 bytes for the admin key with its share built as `chat` builds it and assert it fits the full budget, and give both back.
//  4. Read 50 more bytes for b's only body and assert it fits, then 10 bytes for b's second body and assert it is still refused with `ErrRequestBodiesFull`.
func TestCallersAlreadyHoldingABodyLeaveTheReservedTailToTheAdminAndToAnIdleCaller(t *testing.T) {
	budget := NewBufferBudget(400)
	share := func(caller string) *callerShare { return budget.forCaller(caller, 200).withReservedTail(200) }
	firstOfA, secondOfA, firstOfB, secondOfB := share("a"), share("a"), share("b"), share("b")
	for index, request := range []*callerShare{firstOfA, secondOfA, firstOfB} {
		if err := request.reserve(100); err != nil {
			t.Fatalf("body %d of the first three: %v", index, err)
		}
	}

	if err := secondOfB.reserve(100); !errors.Is(err, ErrRequestBodiesFull) {
		t.Errorf("b's second body with 300 of 400 bytes held = %v, want ErrRequestBodiesFull", err)
	}
	idle := share("c")
	if err := idle.reserve(100); err != nil {
		t.Errorf("body of a caller holding nothing with 300 of 400 bytes held = %v, want it to fit", err)
	}
	admin := budget.forCaller(callerAdmin, 400).withReservedTail(200).asAdmin(true)
	if err := admin.reserve(100); err != nil {
		t.Errorf("admin body with 400 of 400 bytes held = %v, want it to fit", err)
	}
	admin.release(100)
	idle.release(100)
	if err := firstOfB.reserve(50); err != nil {
		t.Errorf("more of b's only body = %v, want it to fit", err)
	}
	if err := secondOfB.reserve(10); !errors.Is(err, ErrRequestBodiesFull) {
		t.Errorf("b's second body while b holds its first = %v, want ErrRequestBodiesFull", err)
	}
}

// Test flow:
//  1. Open qwen to every caller, give the gateway a body budget of four bodies, a per-caller share of two and a reserved tail of two, then stall two bodies from one key and one from another.
//  2. Send another body with the second key and assert it is refused 503, since that key already holds a body.
//  3. Send a body with the admin key and one with no key and assert both are served 200 while the three bodies stall.
func TestTwoKeysStallingBodiesCannotStarveTheAdminOrAnIdleCaller(t *testing.T) {
	body := chatBodyOfBytes("qwen", shareBodyBytes)
	bodyBytes := int64(len(body))
	live := liveWithRealTelemetry(t, func(c *config.Config) {
		c.Server.APIKeys = []string{clientKey, otherClientKey}
		grantAccess(c, map[string]string{"qwen": config.ModelAccessOpen})
		c.Limits.MaxBufferedRequestBytesPerCaller = bodyBytes * 2
		c.Limits.ReservedBufferedRequestBytes = bodyBytes * 2
	})
	live.server.requestBodies = NewBufferBudget(bodyBytes * 4)
	stallBodies(t, live, clientKey, body, 2)
	stallBodies(t, live, otherClientKey, body, 1)

	holder := live.request(t, http.MethodPost, "/v1/chat/completions", body, callerHeaders(otherClientKey))
	admin := live.request(t, http.MethodPost, "/v1/chat/completions", body, adminHeaders())
	keyless := live.request(t, http.MethodPost, "/v1/chat/completions", body, nil)

	if holder.Code != http.StatusServiceUnavailable {
		t.Errorf("second body of a key already holding one = %d (%s), want 503", holder.Code, holder.Body.String())
	}
	if admin.Code != http.StatusOK || keyless.Code != http.StatusOK {
		t.Errorf("body with the admin key = %d, with no key = %d, want 200 for both", admin.Code, keyless.Code)
	}
}

// Test flow:
//  1. Open qwen to every caller, give the gateway a body budget of four bodies, a per-caller share of two and a reserved tail of two, then stall one body from each of four distinct keys so the budget is full.
//  2. Send a body with the admin key and assert it is served 200 while the four bodies stall.
func TestDistinctKeysFillingTheBodyBudgetCannotStarveTheAdmin(t *testing.T) {
	body := chatBodyOfBytes("qwen", shareBodyBytes)
	bodyBytes := int64(len(body))
	keys := []string{clientKey, otherClientKey, "third-client-key", "fourth-client-key"}
	live := liveWithRealTelemetry(t, func(c *config.Config) {
		c.Server.APIKeys = keys
		grantAccess(c, map[string]string{"qwen": config.ModelAccessOpen})
		c.Limits.MaxBufferedRequestBytesPerCaller = bodyBytes * 2
		c.Limits.ReservedBufferedRequestBytes = bodyBytes * 2
	})
	live.server.requestBodies = NewBufferBudget(bodyBytes * int64(len(keys)))
	for _, key := range keys {
		stallBodies(t, live, key, body, 1)
	}

	admin := live.request(t, http.MethodPost, "/v1/chat/completions", body, adminHeaders())

	if admin.Code != http.StatusOK {
		t.Errorf("body with the admin key while four keys fill the budget = %d (%s), want 200", admin.Code, admin.Body.String())
	}
}

// Test flow:
//  1. Give a budget of 400 bytes, a per-caller share of 300 and a reserved tail of 100, read 100 bytes of one body of caller a and 200 of caller b, then read 80 more of a's body and assert they fit, as the control with no second body.
//  2. On a fresh budget, start a second body of a with 10 bytes, read b's 200 bytes, then read 80 more of a's first body and assert they fit, since it was the only body of a when it started.
//  3. Read 10 more bytes of the second body and assert they are refused with `ErrRequestBodiesFull`, since it started beside another body of a and stops short of the tail.
//  4. End the first body and read 100 more bytes of the second, and assert they are still refused with `ErrRequestBodiesFull`, since it keeps the choice it started with.
func TestABodyKeepsTheTailDecisionItStartedWithWhileItsCallerStartsOrEndsAnotherBody(t *testing.T) {
	share := func(budget *BufferBudget, caller string) *callerShare {
		return budget.forCaller(caller, 300).withReservedTail(100)
	}

	alone := NewBufferBudget(400)
	only := share(alone, "a")
	if err := only.reserve(100); err != nil {
		t.Fatalf("first 100 bytes of the only body: %v", err)
	}
	if err := share(alone, "b").reserve(200); err != nil {
		t.Fatalf("200 bytes of b: %v", err)
	}
	if err := only.reserve(80); err != nil {
		t.Errorf("next 80 bytes of the only body = %v, want it to fit", err)
	}

	pair := NewBufferBudget(400)
	first, second := share(pair, "a"), share(pair, "a")
	if err := first.reserve(100); err != nil {
		t.Fatalf("first 100 bytes of the first body: %v", err)
	}
	if err := second.reserve(10); err != nil {
		t.Fatalf("first 10 bytes of the second body: %v", err)
	}
	if err := share(pair, "b").reserve(200); err != nil {
		t.Fatalf("200 bytes of b: %v", err)
	}
	if err := first.reserve(80); err != nil {
		t.Errorf("next 80 bytes of the first body after the second started = %v, want it to fit", err)
	}
	if err := second.reserve(10); !errors.Is(err, ErrRequestBodiesFull) {
		t.Errorf("10 more bytes of the second body = %v, want ErrRequestBodiesFull", err)
	}
	first.release(180)
	if err := second.reserve(100); !errors.Is(err, ErrRequestBodiesFull) {
		t.Errorf("100 more bytes of the second body after the first ended = %v, want ErrRequestBodiesFull", err)
	}
}
