package service

import (
	"log"
	"net/http"
	"runtime/debug"
)

// Guard runs fn and logs a panic instead of letting it end the App and
// every unsaved document with it. It reports whether fn returned
// normally. Goroutines are not covered by Wails' own recovery.
func Guard(what string, fn func()) (ok bool) {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("%s: panic: %v\n%s", what, p, debug.Stack())
		}
	}()
	fn()
	return true
}

// Go runs fn in a guarded goroutine.
func Go(what string, fn func()) { go Guard(what, fn) }

// RecoverHandler answers 500 when a handler panics. Wails serves assets
// on its own goroutines, outside its PanicHandler.
func RecoverHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !Guard("asset "+r.URL.Path, func() { next.ServeHTTP(w, r) }) {
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
	})
}
