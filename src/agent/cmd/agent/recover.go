package main

import (
	"log"
	"runtime/debug"
)

// recoverGoroutine logs a panic recovered from a background goroutine so one
// boundary bug in a single handler/loop cannot take down the whole Agent.
func recoverGoroutine(component string) {
	if r := recover(); r != nil {
		log.Printf("panic recovered in %s: %v\n%s", component, r, debug.Stack())
	}
}
