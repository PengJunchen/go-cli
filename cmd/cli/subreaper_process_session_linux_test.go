//go:build linux

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/session"
	"github.com/pengjunchen/go-cli/internal/tools"
)

const subreaperHandoffBinaryEnvironment = "GO_CLI_REAPER_HANDOFF_TEST_BINARY"

func TestStandaloneSubreaperLinuxHandoffLauncher(t *testing.T) {
	binary := os.Getenv(subreaperHandoffBinaryEnvironment)
	if binary == "" {
		return
	}
	separator := slices.Index(os.Args, "--")
	require.GreaterOrEqual(t, separator, 0)
	require.Less(t, separator+1, len(os.Args))
	require.NoError(t, prepareSubreaperStdioOnlyFixture())
	require.NoError(t, os.Unsetenv(subreaperHandoffBinaryEnvironment))
	// Keep this process's PID as the signal target for the real CLI.
	require.NoError(t, syscall.Exec(binary, append([]string{binary}, os.Args[separator+1:]...), os.Environ()))
}

func TestStandaloneSubreaperLinuxReleasesProcessSessionHandoff(t *testing.T) {
	binary := buildCLIBinary(t)
	launcher, err := os.Executable()
	require.NoError(t, err)
	fixture := newDurableCLIBinaryFixtureWithTools(t, launcher, false, []string{"process_session"})
	t.Cleanup(fixture.server.Close)
	fixture.childEnv = append(fixture.childEnv, subreaperEnvironment+"=1",
		subreaperStdioOnlyFixtureEnvironment+"=1", subreaperHandoffBinaryEnvironment+"="+binary)
	marker := filepath.Join(fixture.workDir, "process-session.pid")
	fixture.peer.setResponsePlan(
		durableCLIToolCall("start-background-check", "process_session", map[string]string{
			"operation": "start",
			"command":   "printf '%s' \"$$\" > " + shellQuote(marker) + "; exec sleep 30",
		}),
		durableCLIFinal("background check started"),
	)

	command, stdout, stderr, wait := fixture.start(t,
		"-test.run=^TestStandaloneSubreaperLinuxHandoffLauncher$", "--",
		"prompt", "-provider=openai", "-output=json", "-approve=auto", "-no-sandbox", "Start a background check")
	var handoff tools.ProcessSessionHandoff
	deadline := time.After(10 * time.Second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for handoff.Kind == "" {
		select {
		case err := <-wait:
			t.Fatalf("supervisor exited before handoff: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
		case <-deadline:
			t.Fatalf("supervisor did not publish a handoff\nstdout: %s\nstderr: %s", stdout.String(), stderr.String())
		case <-tick.C:
			for _, line := range strings.Split(stdout.String(), "\n") {
				var event tools.ProcessSessionHandoff
				if json.Unmarshal([]byte(line), &event) == nil && event.Kind == "process_session_handoff" {
					handoff = event
					break
				}
			}
		}
	}
	require.Len(t, handoff.SessionIDs, 1)
	require.Eventually(t, func() bool { data, _ := os.ReadFile(marker); return len(data) > 0 }, time.Second, 5*time.Millisecond)
	data, err := os.ReadFile(marker)
	require.NoError(t, err)
	leaderPID, err := strconv.Atoi(string(data))
	require.NoError(t, err)
	require.Greater(t, leaderPID, 1)
	require.NoError(t, syscall.Kill(-leaderPID, 0), "the delivered process group must still be live")

	require.NoError(t, command.Process.Signal(syscall.SIGUSR1))
	select {
	case err := <-wait:
		require.NoError(t, err, "SIGUSR1 must release the session through the supervisor\nstdout: %s\nstderr: %s", stdout.String(), stderr.String())
		require.Equal(t, 0, command.ProcessState.ExitCode())
	case <-time.After(5 * time.Second):
		_ = command.Process.Signal(syscall.SIGTERM)
		t.Fatalf("supervisor did not exit after process-session release\nstdout: %s\nstderr: %s", stdout.String(), stderr.String())
	}
	require.ErrorIs(t, syscall.Kill(-leaderPID, 0), syscall.ESRCH, "released process group must be gone")

	catalog, err := session.ListSessionCatalog(t.Context(), fixture.storeDir)
	require.NoError(t, err)
	require.Len(t, catalog, 1)
	rows := fixture.readRows(t, catalog[0].SessionID)
	terminals := requireRunTerminals(t, rows, catalog[0].SessionID, 1)
	require.Equal(t, handoff.RunID, terminals[0].RunID)
	require.NotNil(t, terminals[0].ProcessSessionDelivery)
	require.Equal(t, handoff.SessionIDs, terminals[0].ProcessSessionDelivery.SessionIDs)
	var closureID string
	for _, row := range rows {
		lease := row.ProcessSessionLease
		if lease != nil && lease.SessionID == handoff.SessionIDs[0] && lease.Phase == tools.ProcessSessionLeaseStopped {
			require.True(t, lease.GroupAbsent && lease.LeaderWaited && lease.ReadersJoined)
			closureID = row.ID
		}
	}
	require.NotEmpty(t, closureID, "the invocation must persist the stopped lease")
	require.True(t, slices.ContainsFunc(rows, func(row session.SessionEntry) bool {
		return row.ExecutionResolution != nil && row.ExecutionResolution.ProcessSessionClosureRef == closureID
	}), "the durable action must resolve against the stopped lease")
}
