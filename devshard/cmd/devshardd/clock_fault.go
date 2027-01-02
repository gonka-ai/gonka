package main

import "net/http"

func wrapClockHandler(inner http.Handler, fault func() bool) http.Handler {
	if inner == nil {
		inner = http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fault != nil && fault() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		inner.ServeHTTP(w, r)
	})
}
