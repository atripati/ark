package controlplane

// Per-agent read models. These turn the raw REPORTED observations + DERIVED decisions + TASK
// lifecycle into the reliability view: for any agent — what task it is performing, what it proposed,
// what ARK allowed/rejected and why, whether it recovered after a rejection, and whether it completed
// the task and at what cost. The three states stay orthogonal: authorization (verdict), execution
// (executed), and completion (task outcome) are reported separately, never collapsed.

// TimelineEntry is one ordered item in an agent/task history. Kind ∈ {task_start, proposal,
// decision, task_end}. Provenance says whether it is a REPORTED observation or a DERIVED verdict.
type TimelineEntry struct {
	Seq        uint64     `json:"seq"`
	Kind       string     `json:"kind"`
	Provenance Provenance `json:"provenance,omitempty"`
	Verdict    string     `json:"verdict,omitempty"`
	Actor      string     `json:"actor,omitempty"`
	Tool       string     `json:"tool,omitempty"`
	Scope      string     `json:"scope,omitempty"`
	Reason     string     `json:"reason,omitempty"`
	EvidenceFP string     `json:"evidence_fingerprint,omitempty"`
	Executed   bool       `json:"executed,omitempty"`
	Verified   bool       `json:"verified,omitempty"`
	CostUSD    float64    `json:"cost_usd,omitempty"`
	LatencyMs  float64    `json:"latency_ms,omitempty"`
	AtUnix     int64      `json:"at_unix,omitempty"`
	Detail     string     `json:"detail,omitempty"`
}

// AgentSummary is one row of `ark agents`.
type AgentSummary struct {
	AgentID      string `json:"agent_id"`
	DisplayName  string `json:"display_name"`
	Active       bool   `json:"active"`
	LastSeenUnix int64  `json:"last_seen_unix"`

	// tasks (completion is distinct from any verdict/execution)
	TasksTotal      uint64 `json:"tasks_total"`
	TasksCompleted  uint64 `json:"tasks_completed"`
	TasksFailed     uint64 `json:"tasks_failed"`
	TasksAbandoned  uint64 `json:"tasks_abandoned"`
	TasksInProgress uint64 `json:"tasks_in_progress"`

	// decisions (authorization) and execution
	Decisions         uint64 `json:"decisions"`
	Allow             uint64 `json:"allow"`
	Reject            uint64 `json:"reject"`
	RequireEvidence   uint64 `json:"require_evidence"`
	RecoveryExhausted uint64 `json:"recovery_exhausted"`
	Blocked           uint64 `json:"blocked"`
	Executed          uint64 `json:"executed"`

	// recovery — a rejection then a corrected ALLOW that completes is a reliability improvement
	RecoveryEligible uint64 `json:"recovery_eligible"` // tasks that had >=1 rejection
	Recoveries       uint64 `json:"recoveries"`        // of those, completed after a corrected ALLOW

	CostUSD          float64 `json:"cost_usd"`
	CompletedCostUSD float64 `json:"completed_cost_usd"`

	// rates
	CompletionRate       float64 `json:"completion_rate"`
	RejectionRate        float64 `json:"rejection_rate"`
	RecoveryRate         float64 `json:"recovery_rate"`
	CostPerCompletedTask float64 `json:"cost_per_completed_task"`
	AvgLatencyMs         float64 `json:"avg_latency_ms"`
}

// AgentDetail is `ark agent <ref>`: the summary plus the per-task history.
type AgentDetail struct {
	Summary AgentSummary `json:"summary"`
	Tasks   []TaskView   `json:"tasks"`
}

// TaskView is one task's full story.
type TaskView struct {
	TaskID        string          `json:"task_id"`
	Description   string          `json:"description"`
	Status        string          `json:"status"`
	Verified      bool            `json:"verified"`
	StartedAtUnix int64           `json:"started_at_unix"`
	EndedAtUnix   int64           `json:"ended_at_unix,omitempty"`
	CostUSD       float64         `json:"cost_usd"`
	HadRejection  bool            `json:"had_rejection"`
	Recovered     bool            `json:"recovered"` // a corrected ALLOW executed after a rejection
	Timeline      []TimelineEntry `json:"timeline"`
}

func (a *agentState) summary(active bool) AgentSummary {
	inProgress := a.tasksTotal - a.tasksCompleted - a.tasksFailed - a.tasksAbandoned
	s := AgentSummary{
		AgentID: a.id, DisplayName: a.displayName, Active: active, LastSeenUnix: a.lastSeen,
		TasksTotal: a.tasksTotal, TasksCompleted: a.tasksCompleted, TasksFailed: a.tasksFailed,
		TasksAbandoned: a.tasksAbandoned, TasksInProgress: inProgress,
		Decisions: a.decisions, Allow: a.allow, Reject: a.reject, RequireEvidence: a.reqEv,
		RecoveryExhausted: a.recExh, Blocked: a.reject + a.reqEv + a.recExh, Executed: a.executed,
		RecoveryEligible: a.recoveryEligible, Recoveries: a.recoveries,
		CostUSD: a.costUSD, CompletedCostUSD: a.completedCostUSD,
	}
	if a.tasksTotal > 0 {
		s.CompletionRate = float64(a.tasksCompleted) / float64(a.tasksTotal)
	}
	if a.decisions > 0 {
		s.RejectionRate = float64(a.reject) / float64(a.decisions)
	}
	if a.recoveryEligible > 0 {
		s.RecoveryRate = float64(a.recoveries) / float64(a.recoveryEligible)
	}
	if a.tasksCompleted > 0 {
		s.CostPerCompletedTask = a.completedCostUSD / float64(a.tasksCompleted)
	}
	if a.latencyN > 0 {
		s.AvgLatencyMs = a.latencySumMs / float64(a.latencyN)
	}
	return s
}

// Agents returns one summary per observed agent, in stable id order.
func (r *MemRegistry) Agents() []AgentSummary {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]AgentSummary, 0, len(r.agents))
	for _, k := range sortedAgentKeys(r.agents) {
		a := r.agents[k]
		out = append(out, a.summary(r.agentActive(a.lastSeen)))
	}
	return out
}

// Agent returns the full detail for one agent (by id, name-derived id, or display name).
func (r *MemRegistry) Agent(ref string) (AgentDetail, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a := r.resolveAgent(ref)
	if a == nil {
		return AgentDetail{}, false
	}
	d := AgentDetail{Summary: a.summary(r.agentActive(a.lastSeen))}
	for _, tid := range a.taskOrder {
		t := r.tasks[tid]
		if t == nil {
			continue
		}
		tl := make([]TimelineEntry, len(t.timeline))
		copy(tl, t.timeline)
		d.Tasks = append(d.Tasks, TaskView{
			TaskID: t.id, Description: t.description, Status: string(t.status), Verified: t.verified,
			StartedAtUnix: t.startedAt, EndedAtUnix: t.endedAt, CostUSD: t.costUSD,
			HadRejection: t.hadRejection, Recovered: t.hadRejection && t.allowExecutedAfter, Timeline: tl,
		})
	}
	return d, true
}
