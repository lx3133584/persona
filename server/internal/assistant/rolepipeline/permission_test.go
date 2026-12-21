package rolepipeline

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestStagePermissionAndWorkerDraftBoundaries(t *testing.T) {
	writableStage := assistantwire.RolePipelineStage{Role: "@plan", Kind: assistantwire.RoleStageImplement, ReadOnly: false}
	readonlyStage := assistantwire.RolePipelineStage{Role: "@codeinsight", Kind: assistantwire.RoleStageInvestigate, ReadOnly: true}
	reviewKindStage := assistantwire.RolePipelineStage{Role: "@exec", Kind: assistantwire.RoleStageReview, ReadOnly: false}
	verifyKindStage := assistantwire.RolePipelineStage{Role: "@qa", Kind: assistantwire.RoleStageVerify, ReadOnly: false}

	if capVal, mode := StagePermission(writableStage); capVal != "" || mode != "" {
		t.Fatalf("writable StagePermission = (%q, %q), want empty so resolver precedence applies", capVal, mode)
	}
	for _, st := range []assistantwire.RolePipelineStage{readonlyStage, reviewKindStage, verifyKindStage} {
		if capVal, mode := StagePermission(st); capVal != "readonly" || mode != proto.ModePlan {
			t.Fatalf("readonly StagePermission(%s/%s) = (%q, %q), want (readonly, plan)", st.Role, st.Kind, capVal, mode)
		}
	}

	pBypass := &assistantwire.RolePipeline{TodoID: "t1", PermissionMode: proto.ModeBypass, PermissionExplicit: true}
	dWrite := WorkerDraft(pBypass, writableStage, "box", "/repo")
	if dWrite.ReadonlyWork || dWrite.Capability != "" || dWrite.LegacyPermissionMode != proto.ModeBypass {
		t.Fatalf("explicit bypass writable draft = %+v", dWrite)
	}
	for _, st := range []assistantwire.RolePipelineStage{readonlyStage, reviewKindStage, verifyKindStage} {
		dRO := WorkerDraft(pBypass, st, "box", "/repo")
		if !dRO.ReadonlyWork || dRO.Capability != "readonly" || dRO.LegacyPermissionMode != proto.ModePlan {
			t.Fatalf("readonly stage %s/%s leaked writable permission: %+v", st.Role, st.Kind, dRO)
		}
	}

	pImplicit := &assistantwire.RolePipeline{TodoID: "t2", PermissionMode: proto.ModeBypass, PermissionExplicit: false}
	dImplicit := WorkerDraft(pImplicit, writableStage, "box", "/repo")
	if dImplicit.ReadonlyWork || dImplicit.Capability != "" || dImplicit.LegacyPermissionMode != "" {
		t.Fatalf("non-explicit writable draft must leave explicit layer empty so role presets win: %+v", dImplicit)
	}

	pNarrow := &assistantwire.RolePipeline{TodoID: "t3", PermissionMode: "acceptEdits", PermissionExplicit: true}
	dNarrow := WorkerDraft(pNarrow, writableStage, "box", "/repo")
	if dNarrow.LegacyPermissionMode != "acceptEdits" || dNarrow.Capability != "" {
		t.Fatalf("explicit narrow writable draft = %+v", dNarrow)
	}

	pPlanCap := &assistantwire.RolePipeline{TodoID: "t4", Capability: "plan", PermissionMode: proto.ModePlan, PermissionExplicit: true}
	dPlanCap := WorkerDraft(pPlanCap, writableStage, "box", "/repo")
	if dPlanCap.ReadonlyWork || dPlanCap.Capability != "plan" || dPlanCap.LegacyPermissionMode != proto.ModePlan {
		t.Fatalf("explicit capability=plan draft = %+v", dPlanCap)
	}

	for _, pRO := range []*assistantwire.RolePipeline{
		{TodoID: "t5", Capability: "readonly", PermissionMode: proto.ModePlan, PermissionExplicit: true},
		{TodoID: "t6", PermissionMode: proto.ModePlan},
	} {
		d := WorkerDraft(pRO, writableStage, "box", "/repo")
		if !d.ReadonlyWork || d.Capability != "readonly" || d.LegacyPermissionMode != proto.ModePlan {
			t.Fatalf("readonly pipeline %s escalated writable stage: %+v", pRO.TodoID, d)
		}
	}
}

func TestApplyTaskPermissionAndInheritedWritablePermission(t *testing.T) {
	now := time.Now()
	p := &assistantwire.RolePipeline{
		Stages: []assistantwire.RolePipelineStage{
			{Role: "@plan", Kind: assistantwire.RoleStageImplement, Worktree: true},
			{Role: "@review", Kind: assistantwire.RoleStageReview, ReadOnly: true},
		},
	}
	ApplyTaskPermission(p, true, proto.ModeBypass, "full", true)
	if p.Capability != "readonly" || p.PermissionMode != proto.ModePlan || !p.Stages[0].ReadOnly || p.Stages[0].Worktree {
		t.Fatalf("readonly task did not lock pipeline: %+v", p)
	}
	if got := InheritedWritablePermission(p, 0, "claude"); got != "" {
		t.Fatalf("readonly pipeline inherited %q, want empty", got)
	}

	p2 := &assistantwire.RolePipeline{
		Stages: []assistantwire.RolePipelineStage{
			{Role: "@codeinsight", Kind: assistantwire.RoleStageInvestigate, ReadOnly: true},
			{Role: "@plan", Kind: assistantwire.RoleStageImplement},
			{Role: "@review", Kind: assistantwire.RoleStageReview, ReadOnly: true},
		},
	}
	ApplyTaskPermission(p2, false, proto.ModeBypass, "", false)
	if p2.PermissionExplicit || p2.PermissionMode != proto.ModeBypass {
		t.Fatalf("non-explicit bypass policy = %+v", p2)
	}
	p2.StageSessions = []assistantwire.RolePipelineStageSession{
		{StageIndex: 0, MachineID: "box", SessionID: "s0", Agent: "claude", ReadOnly: true, PermissionMode: proto.ModePlan, At: now},
	}
	if got := InheritedWritablePermission(p2, 1, "claude"); got != proto.ModeBypass {
		t.Fatalf("stage 1 after readonly stage 0 inherited %q, want bypassPermissions", got)
	}

	p3 := &assistantwire.RolePipeline{
		Stages: []assistantwire.RolePipelineStage{
			{Role: "@plan", Kind: assistantwire.RoleStageImplement},
			{Role: "@codexdev", Kind: assistantwire.RoleStageImplement},
			{Role: "@review", Kind: assistantwire.RoleStageReview, ReadOnly: true},
		},
		StageSessions: []assistantwire.RolePipelineStageSession{
			{StageIndex: 0, MachineID: "box", SessionID: "s0", Agent: "claude", PermissionMode: proto.ModeBypass, At: now},
			{StageIndex: 1, MachineID: "box", SessionID: "s1", Agent: "codex", PermissionMode: proto.ModeDefault, At: now.Add(time.Second)},
			{StageIndex: 2, MachineID: "box", SessionID: "s2", Agent: "codex", ReadOnly: true, PermissionMode: proto.ModePlan, At: now.Add(2 * time.Second)},
		},
	}
	if got := InheritedWritablePermission(p3, 0, "claude"); got != proto.ModeBypass {
		t.Fatalf("rework of stage 0 inherited %q, want stage 0's bypassPermissions", got)
	}
	if got := InheritedWritablePermission(p3, 1, "codex"); got != proto.ModeDefault {
		t.Fatalf("rework of stage 1 inherited %q, want stage 1's default", got)
	}
	if got := InheritedWritablePermission(&assistantwire.RolePipeline{
		StageSessions: []assistantwire.RolePipelineStageSession{
			{StageIndex: 0, MachineID: "box", SessionID: "s0", Agent: "codex", PermissionMode: proto.ModeDefault, At: now},
		},
	}, 1, "claude"); got != "" {
		t.Fatalf("cross-runtime advance inherited unrequested codex default %q onto claude", got)
	}
}

func TestSettleWorkerPermissionMatrix(t *testing.T) {
	writable := assistantwire.RolePipelineStage{Role: "@plan", Kind: assistantwire.RoleStageImplement}
	review := assistantwire.RolePipelineStage{Role: "@exec", Kind: assistantwire.RoleStageReview, ReadOnly: true}
	allModes := func(string) bool { return true }

	cases := []struct {
		name     string
		initial  assistantwire.ResolvedLaunchWire
		in       WorkerPermission
		wantCap  string
		wantMode string
		wantSrc  string
	}{
		{
			name:     "inherited bypassPermissions on launcher_default",
			initial:  assistantwire.ResolvedLaunchWire{Runtime: "claude", Capability: "full", Sources: assistantwire.LaunchSourcesWire{Capability: "launcher_default"}},
			in:       WorkerPermission{Stage: writable, CallerCeiling: "full", InheritedMode: proto.ModeBypass, TakesModes: true, SupportsMode: allModes},
			wantCap:  "full",
			wantMode: proto.ModeBypass,
			wantSrc:  "explicit",
		},
		{
			name:     "agent.new bypassPermissions fallback",
			initial:  assistantwire.ResolvedLaunchWire{Runtime: "codex", Capability: "full", Sources: assistantwire.LaunchSourcesWire{Capability: "launcher_default"}},
			in:       WorkerPermission{Stage: writable, CallerCeiling: "full", AgentNewMode: proto.ModeBypass, TakesModes: true, SupportsMode: allModes},
			wantCap:  "full",
			wantMode: proto.ModeBypass,
			wantSrc:  "model_config",
		},
		{
			name:     "AllowAll fallback when inherited and agent.new empty",
			initial:  assistantwire.ResolvedLaunchWire{Runtime: "claude", Capability: "full", Sources: assistantwire.LaunchSourcesWire{Capability: "launcher_default"}},
			in:       WorkerPermission{Stage: writable, CallerCeiling: "full", AllowAll: true, TakesModes: true, SupportsMode: allModes},
			wantCap:  "full",
			wantMode: proto.ModeBypass,
			wantSrc:  "explicit",
		},
		{
			name:     "non-AllowAll falls back to task default",
			initial:  assistantwire.ResolvedLaunchWire{Runtime: "unknown", Capability: "full", Sources: assistantwire.LaunchSourcesWire{Capability: "launcher_default"}},
			in:       WorkerPermission{Stage: writable, CallerCeiling: "full", TaskDefault: proto.ModeDefault, AllowAll: false, TakesModes: true, SupportsMode: allModes},
			wantCap:  "workspace",
			wantMode: proto.ModeDefault,
			wantSrc:  "explicit",
		},
		{
			name:     "tier preset acceptEdits is never overwritten by AllowAll or inherited bypass",
			initial:  assistantwire.ResolvedLaunchWire{Runtime: "claude", Capability: "workspace", LegacyMode: "acceptEdits", Sources: assistantwire.LaunchSourcesWire{Capability: "preset"}},
			in:       WorkerPermission{Stage: writable, CallerCeiling: "full", InheritedMode: proto.ModeBypass, AgentNewMode: proto.ModeBypass, AllowAll: true, TakesModes: true, SupportsMode: allModes},
			wantCap:  "workspace",
			wantMode: "acceptEdits",
			wantSrc:  "preset",
		},
		{
			name:     "readonly review stage never inherits bypassPermissions",
			initial:  assistantwire.ResolvedLaunchWire{Runtime: "claude", Capability: "readonly", LegacyMode: proto.ModePlan, Sources: assistantwire.LaunchSourcesWire{Capability: "explicit"}},
			in:       WorkerPermission{Stage: review, CallerCeiling: "full", InheritedMode: proto.ModeBypass, AgentNewMode: proto.ModeBypass, AllowAll: true, TakesModes: true, SupportsMode: allModes},
			wantCap:  "readonly",
			wantMode: proto.ModePlan,
			wantSrc:  "explicit",
		},
		{
			name:     "readonly caller ceiling locks writable stage readonly",
			initial:  assistantwire.ResolvedLaunchWire{Runtime: "claude", Capability: "readonly", LegacyMode: proto.ModePlan, Sources: assistantwire.LaunchSourcesWire{Capability: "launcher_default"}},
			in:       WorkerPermission{Stage: writable, CallerCeiling: "readonly", InheritedMode: proto.ModeBypass, AgentNewMode: proto.ModeBypass, AllowAll: true, TakesModes: true, SupportsMode: allModes},
			wantCap:  "readonly",
			wantMode: proto.ModePlan,
			wantSrc:  "explicit",
		},
		{
			name:     "workspace caller ceiling clamps inherited bypassPermissions on claude",
			initial:  assistantwire.ResolvedLaunchWire{Runtime: "claude", Capability: "workspace", Sources: assistantwire.LaunchSourcesWire{Capability: "launcher_default"}},
			in:       WorkerPermission{Stage: writable, CallerCeiling: "workspace", InheritedMode: proto.ModeBypass, AgentNewMode: proto.ModeBypass, AllowAll: true, TakesModes: true, SupportsMode: allModes},
			wantCap:  "workspace",
			wantMode: "acceptEdits",
			wantSrc:  "explicit",
		},
		{
			name:     "workspace caller ceiling clamps preset bypassPermissions defense in depth",
			initial:  assistantwire.ResolvedLaunchWire{Runtime: "codex", Capability: "workspace", LegacyMode: proto.ModeBypass, Sources: assistantwire.LaunchSourcesWire{Capability: "preset"}},
			in:       WorkerPermission{Stage: writable, CallerCeiling: "workspace", TakesModes: true, SupportsMode: allModes},
			wantCap:  "workspace",
			wantMode: proto.ModeDefault,
			wantSrc:  "preset",
		},
		{
			name:     "agent.new plan never turns writable stage into plan",
			initial:  assistantwire.ResolvedLaunchWire{Runtime: "claude", Capability: "full", Sources: assistantwire.LaunchSourcesWire{Capability: "launcher_default"}},
			in:       WorkerPermission{Stage: writable, CallerCeiling: "full", AgentNewMode: proto.ModePlan, AllowAll: true, TakesModes: true, SupportsMode: allModes},
			wantCap:  "full",
			wantMode: proto.ModeBypass,
			wantSrc:  "explicit",
		},
		{
			name:     "unsupported inherited falls through to supported agent.new before AllowAll",
			initial:  assistantwire.ResolvedLaunchWire{Runtime: "codex", Capability: "full", Sources: assistantwire.LaunchSourcesWire{Capability: "launcher_default"}},
			in:       WorkerPermission{Stage: writable, CallerCeiling: "full", InheritedMode: "acceptEdits", AgentNewMode: proto.ModeDefault, AllowAll: true, TakesModes: true, SupportsMode: func(m string) bool { return m != "acceptEdits" }},
			wantCap:  "workspace",
			wantMode: proto.ModeDefault,
			wantSrc:  "model_config",
		},
		{
			name:     "no-mode runtime stays unset",
			initial:  assistantwire.ResolvedLaunchWire{Runtime: "omp", Capability: "full", Sources: assistantwire.LaunchSourcesWire{Capability: "launcher_default"}},
			in:       WorkerPermission{Stage: writable, CallerCeiling: "full", InheritedMode: proto.ModeBypass, TakesModes: false, SupportsMode: allModes},
			wantCap:  "full",
			wantMode: "",
			wantSrc:  "launcher_default",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.initial
			SettleWorkerPermission(&r, tc.in)
			if r.Capability != tc.wantCap || r.LegacyMode != tc.wantMode || r.Sources.Capability != tc.wantSrc {
				t.Fatalf("settled = (cap=%q, mode=%q, src=%q), want (%q, %q, %q)",
					r.Capability, r.LegacyMode, r.Sources.Capability, tc.wantCap, tc.wantMode, tc.wantSrc)
			}
		})
	}
}

func TestBindStageSessionPreservesPermissionMetadataAndHandoffChecksMode(t *testing.T) {
	now := time.Now()
	p := &assistantwire.RolePipeline{
		Current: 1,
		Stages: []assistantwire.RolePipelineStage{
			{Role: "@plan", Kind: assistantwire.RoleStageImplement},
			{Role: "@review", Kind: assistantwire.RoleStageReview, ReadOnly: true},
		},
	}
	if !BindStageSession(p, assistantwire.RolePipelineStageSession{
		StageIndex: 0, MachineID: "box", SessionID: "s0", Agent: "claude",
		Launcher: "custom-claude", Model: "m1", Channel: "shell:custom-claude",
		PermissionMode: proto.ModeBypass, Cwd: "/repo",
	}, now) {
		t.Fatal("initial stage 0 bind returned false")
	}
	// Simulates dispatchParallelVerify re-binding Stage 0 with sparse metadata while Current==1.
	if BindStageSession(p, assistantwire.RolePipelineStageSession{
		StageIndex: 0, MachineID: "box", SessionID: "s0", Agent: "claude", Cwd: "/repo",
	}, now.Add(time.Second)) {
		t.Fatal("sparse re-bind of identical stage 0 session should be a no-op")
	}
	ss, ok := StageSessionFor(p, 0)
	if !ok || ss.PermissionMode != proto.ModeBypass || ss.Launcher != "custom-claude" || ss.Channel != "shell:custom-claude" {
		t.Fatalf("stage 0 metadata lost: %+v", ss)
	}
	if !StageNeedsNewAgent(ss, StageLaunch{Runtime: "claude", Launcher: "custom-claude", Model: "m1", Channel: "shell:custom-claude", PermissionMode: "acceptEdits"}) {
		t.Fatal("different PermissionMode must force a new stage agent")
	}
	if StageNeedsNewAgent(ss, StageLaunch{Runtime: "claude", Launcher: "custom-claude", Model: "m1", Channel: "shell:custom-claude", PermissionMode: proto.ModeBypass}) {
		t.Fatal("matching PermissionMode must allow session reuse")
	}
	pExplicit := &assistantwire.RolePipeline{
		Current: 0, PermissionExplicit: true, PermissionMode: "acceptEdits",
		Stages: []assistantwire.RolePipelineStage{{Role: "@plan", Kind: assistantwire.RoleStageImplement}},
	}
	unknownPrev := assistantwire.RolePipelineStageSession{StageIndex: 0, MachineID: "box", SessionID: "s_old", Agent: "claude", Launcher: "custom-claude"}
	if !NeedsHandoff(pExplicit, unknownPrev, StageLaunch{Runtime: "claude", Launcher: "custom-claude", PermissionMode: "acceptEdits"}) {
		t.Fatal("explicit task permission with unknown previous PermissionMode must fail closed and hand off")
	}
}
