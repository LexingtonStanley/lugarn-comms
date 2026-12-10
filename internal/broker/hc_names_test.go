package broker

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/LexingtonStanley/lugarn-comms/internal/hc"
	"github.com/LexingtonStanley/lugarn-comms/internal/hc/hctest"
	"github.com/LexingtonStanley/lugarn-comms/internal/model"
	"github.com/LexingtonStanley/lugarn-comms/internal/store"
	"github.com/LexingtonStanley/lugarn-comms/internal/wire"
)

// hcLeftover adds a finished terminal to the fake core. With record, it's one
// of team t's own, as a first run's terminal that was never removed.
func hcLeftover(t *testing.T, i *Integration, path, address, name string, labels map[string]string, record bool) {
	t.Helper()
	state, e := hctest.Read(path)
	must(t, e)
	state.Terminals = append(state.Terminals, hc.Terminal{Address: address, Name: &name, Labels: labels, State: "finished", ExitCode: ptr(0)})
	must(t, hctest.Write(path, state))
	if record {
		must(t, i.b.db.Write(context.Background(), func(tx *store.Tx) error {
			return tx.PutHCTerminal(store.HCTerminal{Team: "t", Core: state.Hello.Core.ID, Address: address, Member: ptr("writer"), PID: 77})
		}))
	}
}

func hcCalls(t *testing.T, path, method string) []string {
	t.Helper()
	state, e := hctest.Read(path)
	must(t, e)
	var out []string
	for _, call := range state.Calls {
		if call.Method == method {
			var params map[string]any
			must(t, json.Unmarshal(call.Params, &params))
			if address, ok := params["terminal"].(string); ok {
				out = append(out, address)
			}
		}
	}
	return out
}

func hcNamed(t *testing.T, path, name string) []hc.Terminal {
	t.Helper()
	state, e := hctest.Read(path)
	must(t, e)
	var out []hc.Terminal
	for _, v := range state.Terminals {
		if v.Name != nil && *v.Name == name {
			out = append(out, v)
		}
	}
	return out
}

func hcPaneMember(t *testing.T, i *Integration, id string, recorded *string) model.Member {
	t.Helper()
	var m *model.Member
	must(t, i.b.db.Write(context.Background(), func(tx *store.Tx) error {
		patch := store.MemberPatch{Harness: ptr(ptr(model.HarnessPi)), Mode: ptr(ptr(model.ModePane))}
		if recorded != nil {
			patch.HerdrAgent = ptr(recorded)
		}
		if e := tx.UpdateMember(id, patch, i.b.now()); e != nil {
			return e
		}
		var e error
		m, e = tx.GetMember(id)
		return e
	}))
	return *m
}

func TestHCNameStableOverFinishedTerminals(t *testing.T) {
	i, path, _ := hcFake(t)
	ctx := context.Background()
	runnerReady(t, i.b)
	r := i.Runner("t", RunnerOptions{Binary: func(model.Harness) (string, error) { return i.opts.Binary, nil }})
	must(t, r.acquire(ctx))
	ours := i.hcLabels("t", "member")
	foreign := map[string]string{"herdr.space": "spother"}

	// The writer's first-run terminal finished and stayed. The next launch
	// removes it and keeps the recorded name, rather than a second "writer".
	hcLeftover(t, i, path, "t50", "writer", ours, true)
	writer := hcPaneMember(t, i, "writer", ptr("writer"))
	must(t, r.opts.PaneLifecycle.Open(ctx, writer, model.LeaseCauseStart))
	if named := hcNamed(t, path, "writer"); len(named) != 1 || named[0].State != "live" || named[0].Address == "t50" {
		t.Fatal("the name must move to the new terminal alone", named)
	}
	if removed := hcCalls(t, path, "terminal.rm"); len(removed) != 1 || removed[0] != "t50" {
		t.Fatal(removed)
	}

	// Somebody else's finished terminal keeps its name: a recorded name fails
	// the launch with name_taken and nothing of theirs is touched...
	hcLeftover(t, i, path, "t60", "reviewer", foreign, false)
	reviewer := hcPaneMember(t, i, "reviewer", ptr("reviewer"))
	code(t, r.opts.PaneLifecycle.Open(ctx, reviewer, model.LeaseCauseStart), model.ErrorNameTaken)
	if named := hcNamed(t, path, "reviewer"); len(named) != 1 || named[0].Address != "t60" {
		t.Fatal(named)
	}
	for _, method := range []string{"terminal.rm", "terminal.kill"} {
		for _, address := range hcCalls(t, path, method) {
			if address == "t60" {
				t.Fatal(method, "touched another terminal")
			}
		}
	}

	// ...and a new name skips it, as it skips a live one.
	must(t, i.b.db.Write(ctx, func(tx *store.Tx) error {
		if e := tx.InsertMember(store.MemberParams{ID: "fresh", TeamID: "t", Name: "reviewer2", Kind: model.MemberKindAgent, Origin: model.MemberOriginSpec, State: model.MemberStateStopped, Role: ptr(model.RoleCustom), Harness: ptr(model.HarnessPi), Profile: ptr(model.ProfileWorkspace), Mode: ptr(model.ModePane), Folder: ptr(i.b.opts.StateDir), Brief: ptr("brief"), Position: ptr(int64(5))}); e != nil {
			return e
		}
		return tx.InsertLease("fresh", model.Lease{Driver: model.DriverNone}, i.b.now())
	}))
	hcLeftover(t, i, path, "t70", "reviewer2", foreign, false)
	var fresh *model.Member
	must(t, i.b.db.Read(ctx, func(tx *store.Tx) error { var e error; fresh, e = tx.GetMember("fresh"); return e }))
	must(t, r.opts.PaneLifecycle.Open(ctx, *fresh, model.LeaseCauseStart))
	must(t, i.b.db.Read(ctx, func(tx *store.Tx) error { var e error; fresh, e = tx.GetMember("fresh"); return e }))
	if fresh.HerdrName == nil || *fresh.HerdrName != "reviewer2-2" {
		t.Fatal("a finished terminal's name is not free", fresh.HerdrName)
	}
}

// A new member whose name the team's own finished terminal has (a member
// removed and added again with a new id) takes the name back.
func TestHCNewMemberTakesBackTeamsFinishedName(t *testing.T) {
	i, path, _ := hcFake(t)
	ctx := context.Background()
	runnerReady(t, i.b)
	r := i.Runner("t", RunnerOptions{Binary: func(model.Harness) (string, error) { return i.opts.Binary, nil }})
	must(t, r.acquire(ctx))
	hcLeftover(t, i, path, "t50", "manager", i.hcLabels("t", "member"), true)
	must(t, i.b.db.Write(ctx, func(tx *store.Tx) error {
		if e := tx.InsertMember(store.MemberParams{ID: "manager-new-id", TeamID: "t", Name: "manager", Kind: model.MemberKindAgent, Origin: model.MemberOriginSpec, State: model.MemberStateStopped, Role: ptr(model.RoleCustom), Harness: ptr(model.HarnessPi), Profile: ptr(model.ProfileWorkspace), Mode: ptr(model.ModePane), Folder: ptr(i.b.opts.StateDir), Brief: ptr("brief"), Position: ptr(int64(5))}); e != nil {
			return e
		}
		return tx.InsertLease("manager-new-id", model.Lease{Driver: model.DriverNone}, i.b.now())
	}))
	var m *model.Member
	must(t, i.b.db.Read(ctx, func(tx *store.Tx) error { var e error; m, e = tx.GetMember("manager-new-id"); return e }))
	must(t, r.opts.PaneLifecycle.Open(ctx, *m, model.LeaseCauseStart))
	if named := hcNamed(t, path, "manager"); len(named) != 1 || named[0].State != "live" {
		t.Fatal(named)
	}
}

// Bringing a member onto comms leaves the person's terminal, finished, and
// the managed terminal takes its name.
func TestHCBringKeepsPersonsFinishedTerminal(t *testing.T) {
	i, path, s := hcFake(t)
	ctx := context.Background()
	s.Terminals[0].Name = ptr("outside")
	must(t, hctest.Write(path, s))
	v := s.Terminals[0]
	spec := model.TeamSpec{Version: 1, ID: "adopted", Name: "adopted", Pattern: model.PatternCustom, Herdr: &model.HerdrSettings{Server: ptr("lugarn-test-fake"), Backend: ptr(model.HerdrBackendChoiceHC)}, Members: []model.MemberSpec{{ID: "outside", Name: "outside", Role: model.RoleCustom, Harness: model.HarnessPi, Mode: model.ModePane, Profile: model.ProfileWorkspace, Folder: v.Foreground.Cwd, Brief: "test"}}, Grid: []model.GridEdge{}}
	_, e := i.b.AdoptTeam(ctx, wire.AdoptTeamRequest{Spec: spec, Backend: ptr(model.HerdrBackendHC), Workspace: v.Labels["herdr.space"], Members: []wire.AdoptMember{{Member: "outside", Pane: v.Address, Agent: "outside"}}})
	must(t, e)
	must(t, i.b.db.Write(ctx, func(tx *store.Tx) error {
		return tx.UpdateTeam("adopted", store.TeamPatch{State: ptr(model.TeamStateStarting)}, i.b.now())
	}))
	r := i.Runner("adopted", RunnerOptions{Binary: func(model.Harness) (string, error) { return i.opts.Binary, nil }})
	must(t, r.acquire(ctx))
	var member *model.Member
	must(t, i.b.db.Read(ctx, func(tx *store.Tx) error { var e error; member, e = tx.GetMember("outside"); return e }))
	lifecycle := &integrationLifecycle{i: i, r: r}
	must(t, lifecycle.bringOntoComms(ctx, *member, model.Request{Args: map[string]any{"pane": v.Address, "terminal": v.Address, "expected_session": nil}}))
	named := hcNamed(t, path, "outside")
	if len(named) != 2 || named[0].Address != v.Address || named[0].State != "finished" || named[1].State != "live" {
		t.Fatal(named)
	}
	if removed := hcCalls(t, path, "terminal.rm"); len(removed) != 0 {
		t.Fatal("removed the person's terminal", removed)
	}
}

// A name another terminal holds fails that member's launch. The runner records
// it on the member and carries on with the team.
func TestRunnerCarriesOnAfterNameTaken(t *testing.T) {
	i, path, _ := hcFake(t)
	ctx := context.Background()
	runnerReady(t, i.b)
	r := i.Runner("t", RunnerOptions{Binary: func(model.Harness) (string, error) { return i.opts.Binary, nil }})
	must(t, r.acquire(ctx))
	state, e := hctest.Read(path)
	must(t, e)
	state.Terminals = append(state.Terminals, hc.Terminal{Address: "t40", Name: ptr("writer"), PID: ptr(int64(5)), Labels: map[string]string{}, State: "live"})
	must(t, hctest.Write(path, state))
	writer := hcPaneMember(t, i, "writer", ptr("writer"))
	must(t, r.workMember(ctx, writer))
	must(t, i.b.db.Read(ctx, func(tx *store.Tx) error {
		m, e := tx.GetMember("writer")
		if e != nil {
			return e
		}
		if m.State != model.MemberStateStopped || m.StopReason == nil || *m.StopReason != model.StopReasonLaunchFailed {
			t.Fatal(m.State, m.StopReason)
		}
		return nil
	}))
	if !memberLaunchError(model.NewError(model.ErrorNameTaken, "x")) || memberLaunchError(model.NewError(model.ErrorInternal, "x")) || memberLaunchError(nil) {
		t.Fatal("memberLaunchError")
	}
}
