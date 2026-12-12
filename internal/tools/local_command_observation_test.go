package tools

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestProcessSessionEscalatedCleanupIsNotAnObservedExit(t *testing.T) {
	for _, escalated := range []bool{false, true} {
		session := &managedProcessSession{done: make(chan struct{})}
		code := 0
		session.finish(managedLocalResult{containmentProven: true, readersJoined: true, escalated: escalated}, &code)
		status, observed := session.statusAndExitCode()
		assert.Equal(t, ProcessSessionExited, status)
		if escalated {
			assert.Nil(t, observed)
		} else {
			assert.Equal(t, &code, observed)
		}
	}
}
