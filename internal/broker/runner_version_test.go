package broker

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/LexingtonStanley/lugarn-comms/internal/model"
	"github.com/LexingtonStanley/lugarn-comms/internal/store"
	"github.com/LexingtonStanley/lugarn-comms/internal/version"
	"github.com/LexingtonStanley/lugarn-comms/internal/wire"
)

// currentLauncher brings up a runner of this build, as start-team's real
// launcher waits for its first heartbeat.
type currentLauncher struct {
	b      *Broker
	runner *Runner
}

func (l *currentLauncher) Launch(ctx context.Context, t store.Team) error {
	l.runner = NewRunner(l.b, t.ID, RunnerOptions{PID: 301})
	return l.runner.acquire(ctx)
}

// olderLauncher is a v0.1.4 runner: its acquire writes exactly v0.1.4's
// heartbeat and never touches runner_version.
type olderLauncher struct{ b *Broker }

func (l olderLauncher) Launch(ctx context.Context, t store.Team) error {
	db, e := sql.Open("sqlite", filepath.Join(l.b.opts.StateDir, "comms.db"))
	if e != nil {
		return e
	}
	defer db.Close()
	now := model.FormatTime(l.b.now().Time)
	if _, e = db.ExecContext(ctx, `UPDATE teams SET runner_state = ?, runner_pid = ?, runner_pane = ?,
 runner_started_at = ?, runner_heartbeat_at = ?, updated_at = ? WHERE id = ?`, "up", 404, nil, now, now, now, t.ID); e != nil {
		return e
	}
	_, e = db.ExecContext(ctx, `UPDATE teams SET state = 'running' WHERE id = ?`, t.ID)
	return e
}

func runnerVersion(t *testing.T, b *Broker) (model.RunnerState, *string) {
	t.Helper()
	out, e := b.Status(context.Background(), wire.StatusRequest{Team: ptr("t")})
	must(t, e)
	if len(out.Teams) != 1 {
		t.Fatal(out)
	}
	return out.Teams[0].Runner.State, out.Teams[0].Runner.Version
}

func TestRunnerVersionFollowsTheRunnerThatIsUp(t *testing.T) {
	saved := version.Version
	version.Version = "v0.1.5-test"
	t.Cleanup(func() { version.Version = saved })
	b, _ := setup(t)
	ctx := context.Background()
	_, e := b.StopTeam(ctx, wire.StopTeamRequest{Team: "t"})
	must(t, e)
	if _, v := runnerVersion(t, b); v != nil {
		t.Fatal("a store migrated from v0.1.4 has no runner version", *v)
	}

	launcher := &currentLauncher{b: b}
	b.opts.Launcher = launcher
	started, e := b.StartTeam(ctx, wire.StartTeamRequest{Team: "t"})
	must(t, e)
	if v := started.Team.Runner.Version; v == nil || *v != "v0.1.5-test" {
		t.Fatal("start-team must return the new runner's version", v)
	}
	must(t, launcher.runner.heartbeat(ctx)) // and every heartbeat keeps it
	if state, v := runnerVersion(t, b); state != model.RunnerStateUp || v == nil || *v != "v0.1.5-test" {
		t.Fatal(state, v)
	}

	// Stopped: still the version of the runner that was last up.
	_, e = b.StopTeam(ctx, wire.StopTeamRequest{Team: "t"})
	must(t, e)
	if state, v := runnerVersion(t, b); state != model.RunnerStateDown || v == nil || *v != "v0.1.5-test" {
		t.Fatal("stop must keep the last runner's version", state, v)
	}

	// An older runner never writes the version, so start-team clears it:
	// up with null means "older than v0.1.5, restart to upgrade".
	b.opts.Launcher = olderLauncher{b}
	started, e = b.StartTeam(ctx, wire.StartTeamRequest{Team: "t"})
	must(t, e)
	if state, v := runnerVersion(t, b); state != model.RunnerStateUp || v != nil || started.Team.Runner.Version != nil {
		t.Fatal("an older runner inherited a newer runner's version", state, v)
	}
}
