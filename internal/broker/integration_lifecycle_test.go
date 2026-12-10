package broker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/LexingtonStanley/lugarn-comms/internal/herdr"
	"github.com/LexingtonStanley/lugarn-comms/internal/model"
	"github.com/LexingtonStanley/lugarn-comms/internal/policy"
	"github.com/LexingtonStanley/lugarn-comms/internal/store"
)

type lifecycleHerdr struct {
	adapterHerdr
	env    map[string]string
	args   []string
	closed int
}

func (h *lifecycleHerdr) OpenTab(_ context.Context, _ string, _ string, _ string, env map[string]string) (herdr.Tab, error) {
	h.env = env
	return herdr.Tab{ID: "tab-owned", RootPane: "pane-owned", Workspace: "workspace-owned"}, nil
}
func (h *lifecycleHerdr) CloseTab(context.Context, string) error { h.closed++; return nil }
func (h *lifecycleHerdr) RunCommand(_ context.Context, _ string, args ...string) error {
	if len(args) > 1 && args[1] == "pane-launch" {
		return os.WriteFile(filepath.Join(filepath.Dir(h.env["LUGARN_COMMS_PANE_CONFIG"]), "pane-started"), []byte("ready"), 0600)
	}
	return os.WriteFile(filepath.Join(filepath.Dir(h.env["LUGARN_COMMS_PANE_CONFIG"]), "shell-ready"), []byte("ready"), 0600)
}
func (h *lifecycleHerdr) StartAgent(_ context.Context, o herdr.StartOptions) (herdr.Agent, error) {
	h.args = o.Args
	return herdr.Agent{Activity: model.ActivityBlocked}, nil
}
func TestIntegrationPaneLaunchAndSessionBeforePane(t *testing.T) {
	for _, harness := range []model.Harness{model.HarnessClaude, model.HarnessCodex} {
		t.Run(string(harness), func(t *testing.T) {
			b, _ := setup(t)
			t.Setenv("CODEX_HOME", t.TempDir())
			ctx := context.Background()
			must(t, b.db.Write(ctx, func(tx *store.Tx) error {
				if e := tx.UpdateTeam("t", store.TeamPatch{HerdrWorkspace: ptr(ptr("workspace-owned"))}, b.now()); e != nil {
					return e
				}
				return tx.UpdateMember("writer", store.MemberPatch{Harness: ptr(&harness), Mode: ptr(ptr(model.ModePane)), Model: ptr(ptr("member-model[1m]"))}, b.now())
			}))
			runnerReady(t, b)
			client := &lifecycleHerdr{}
			binary, e := os.Executable()
			must(t, e)
			// The member's model wins over the host's configured one.
			hostModels := map[model.Harness]string{harness: "host-model"}
			integration, e := NewIntegration(b, IntegrationOptions{Binary: binary, HomeDir: t.TempDir(), Models: hostModels, Herdr: func(string) HerdrAPI { return client }})
			must(t, e)
			r := integration.Runner("t", RunnerOptions{})
			r.opts.Files = fakeLaunchFiles{}
			r.opts.Binary = func(model.Harness) (string, error) { return binary, nil }
			r.opts.Processes = &fakeProcesses{alive: true, birth: "fake"}
			var prompt string
			var briefLaunch TurnLaunch
			r.opts.Headless = &headlessStub{fn: func(s turnStart) {
				prompt, briefLaunch = s.prompt, s.launch
				session := ptr("00000000-0000-4000-8000-000000000001")
				if harness == model.HarnessCodex {
					writeCodexRollout(t, *session, s.launch.Workdir)
				} else {
					session = s.launch.Session // Claude reports the id the broker assigned
				}
				s.handle.complete(TurnOutcome{Acknowledged: true, Session: session, ExitCode: ptr(int64(0)), Text: "ready"})
			}}
			must(t, r.acquire(ctx))
			sendToWriter(t, b, "task must wait for pane")
			var m *model.Member
			must(t, b.db.Read(ctx, func(tx *store.Tx) error { var e error; m, e = tx.GetMember("writer"); return e }))
			if harness == model.HarnessCodex {
				m, e = r.launchHeadless(ctx, *m, model.LeaseCauseStart)
				must(t, e)
			}
			must(t, r.opts.PaneLifecycle.Open(ctx, *m, model.LeaseCauseStart))
			must(t, b.db.Read(ctx, func(tx *store.Tx) error {
				v, e := tx.GetMember(m.ID)
				if e != nil {
					return e
				}
				if v.State != model.MemberStateRunning || v.Lease.Driver != model.DriverPane || v.Activity == nil || *v.Activity != model.ActivityBlocked || v.Herdr == nil || v.Herdr.Agent == nil || *v.Herdr.Agent != "writer" {
					t.Fatal(v)
				}
				queued, e := tx.NextDeliveries(m.ID, 0)
				if e != nil {
					return e
				}
				if len(queued) != 1 {
					t.Fatal("brief-only turn consumed task")
				}
				turns, e := tx.ListTurns(m.ID, 10)
				if e != nil {
					return e
				}
				// Claude runs the brief-only turn too (decision 93), so its pane opens
				// on a briefed session even when no task is queued.
				if len(turns) != 1 || len(turns[0].Consumed) != 0 || len(turns[0].AutoReplies) != 0 || !strings.HasSuffix(prompt, policy.WaitForTaskLine) {
					t.Fatal(turns, prompt)
				}
				s, e := tx.GetMemberSession(m.ID, *v.Session)
				if e != nil || s.BriefedAt == nil {
					t.Fatal("brief-only turn left the session unbriefed", s, e)
				}
				return nil
			}))
			if briefLaunch.Model != "member-model[1m]" || !slices.Contains(client.args, "member-model[1m]") || slices.Contains(client.args, "host-model") {
				t.Fatal("member model did not reach the launch", briefLaunch.Model, client.args)
			}
			if harness == model.HarnessClaude {
				if !briefLaunch.NewSession || !slices.Contains(client.args, "--resume") || slices.Contains(client.args, "--session-id") {
					t.Fatal("Claude must create its session headless, then resume it in the pane", briefLaunch, client.args)
				}
			}
			var before, after *model.Member
			must(t, b.db.Read(ctx, func(tx *store.Tx) error { var e error; before, e = tx.GetMember("writer"); return e }))
			if e := r.opts.PaneLifecycle.Open(ctx, *before, model.LeaseCauseOpenTerminal); e == nil {
				t.Fatal("expected refusal")
			}
			must(t, b.db.Read(ctx, func(tx *store.Tx) error { var e error; after, e = tx.GetMember("writer"); return e }))
			if after.State != before.State || after.Lease.Generation != before.Lease.Generation {
				t.Fatal("refusal changed healthy member", after)
			}
		})
	}
}

// Windows fakes observe the generated capsule instead of starting a shell.
func (h *lifecycleHerdr) Agents(context.Context) ([]herdr.Agent, error) {
	if h.env == nil {
		return nil, nil
	}
	raw, e := os.ReadFile(h.env["LUGARN_COMMS_PANE_CONFIG"])
	if e != nil {
		return nil, e
	}
	var config paneLaunchCapsule
	if e = json.Unmarshal(raw, &config); e != nil {
		return nil, e
	}
	return []herdr.Agent{{Kind: string(config.Harness), Pane: "pane-owned", Workspace: "workspace-owned", Activity: model.ActivityBlocked}}, nil
}
func (h *lifecycleHerdr) RenameAgent(context.Context, string, string) error {
	raw, e := os.ReadFile(h.env["LUGARN_COMMS_PANE_CONFIG"])
	if e != nil {
		return e
	}
	var config paneLaunchCapsule
	if e = json.Unmarshal(raw, &config); e != nil {
		return e
	}
	h.args = config.Args
	return nil
}

// pi can't run headless, so its pane launch carries its brief in a private
// launch file named in argv, and its launch counts as briefed (decision 93).
func TestIntegrationPiPaneLaunchCarriesBrief(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX pane shell")
	}
	b, _ := setup(t)
	ctx := context.Background()
	must(t, b.db.Write(ctx, func(tx *store.Tx) error {
		if e := tx.UpdateTeam("t", store.TeamPatch{HerdrWorkspace: ptr(ptr("workspace-owned"))}, b.now()); e != nil {
			return e
		}
		return tx.UpdateMember("writer", store.MemberPatch{Harness: ptr(ptr(model.HarnessPi)), Mode: ptr(ptr(model.ModePane)), Model: ptr(ptr("sonnet:high"))}, b.now())
	}))
	runnerReady(t, b)
	client := &lifecycleHerdr{}
	binary, e := os.Executable()
	must(t, e)
	integration, e := NewIntegration(b, IntegrationOptions{Binary: binary, HomeDir: t.TempDir(), Herdr: func(string) HerdrAPI { return client }})
	must(t, e)
	r := integration.Runner("t", RunnerOptions{})
	r.opts.Files = fakeLaunchFiles{}
	r.opts.Binary = func(model.Harness) (string, error) { return binary, nil }
	r.opts.Headless = &headlessStub{err: errors.New("pi must not run headless")}
	must(t, r.acquire(ctx))
	var m *model.Member
	must(t, b.db.Read(ctx, func(tx *store.Tx) error { var e error; m, e = tx.GetMember("writer"); return e }))
	must(t, r.opts.PaneLifecycle.Open(ctx, *m, model.LeaseCauseStart))
	must(t, b.db.Read(ctx, func(tx *store.Tx) error { var e error; m, e = tx.GetMember("writer"); return e }))
	path := filepath.Join(b.opts.StateDir, "launch", *m.Lease.Launch, briefFileName)
	if len(client.args) != 3 || client.args[0] != "--model" || client.args[1] != "sonnet:high" || client.args[2] != "@"+path {
		t.Fatal(client.args)
	}
	raw, e := os.ReadFile(path)
	must(t, e)
	if info, e := os.Stat(path); e != nil || info.Mode().Perm() != 0600 {
		t.Fatal("brief file must be private", info, e)
	}
	must(t, b.db.Read(ctx, func(tx *store.Tx) error {
		seal, briefed, e := tx.PaneContext(*m.Lease.Launch)
		if e != nil {
			return e
		}
		if !briefed || !strings.HasPrefix(string(raw), policy.PreambleLine(seal)) || !strings.HasSuffix(string(raw), policy.WaitForTaskLine) {
			t.Fatal(briefed, string(raw))
		}
		turns, e := tx.ListTurns(m.ID, 10)
		if e == nil && len(turns) != 0 {
			t.Fatal("pi ran a headless turn")
		}
		return e
	}))
}
