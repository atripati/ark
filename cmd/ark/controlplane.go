package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/atripati/ark/pkg/controlplane"
)

func controlPlaneAddr() string {
	if addr := os.Getenv("ARK_CONTROL_ADDR"); addr != "" {
		return addr
	}
	return controlplane.DefaultAddr
}

// controlToken returns the shared control token (ARK_CONTROL_TOKEN) a trusted integration uses to
// publish ARK DERIVED decisions. Empty when unset.
func controlToken() string { return os.Getenv("ARK_CONTROL_TOKEN") }

func runServe() {
	addr := controlPlaneAddr()
	// Checked before opening any storage, so a refused address leaves nothing behind.
	if err := controlplane.ValidateLoopbackAddr(addr); err != nil {
		fmt.Fprintf(os.Stderr, "ark serve: %v\n", err)
		os.Exit(1)
	}

	server := controlplane.NewServer(version).WithControlToken(controlToken())

	// Durable storage is opt-in via ARK_CONTROL_DB. Unset => in-memory (lost on exit).
	var sqliteReg *controlplane.SQLiteRegistry
	storage := "in-memory (set ARK_CONTROL_DB=<path> for durable SQLite)"
	if dbPath := os.Getenv("ARK_CONTROL_DB"); dbPath != "" {
		cfg := controlplane.DefaultSQLiteConfig()
		if s := os.Getenv("ARK_CONTROL_SYNC"); s != "" {
			cfg.Sync = s // NORMAL (default) | FULL — see DURABILITY.md
		}
		if s := os.Getenv("ARK_CONTROL_CHECKPOINT"); s != "" {
			if d, err := time.ParseDuration(s); err == nil {
				cfg.CheckpointEvery = d
			}
		}
		reg, err := controlplane.OpenSQLiteRegistryConfig(dbPath, cfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ark serve: open control db %s: %v\n", dbPath, err)
			os.Exit(1)
		}
		server.WithRegistry(reg)
		sqliteReg = reg
		storage = fmt.Sprintf("durable sqlite (WAL, synchronous=%s, checkpoint=%s): %s",
			strings.ToUpper(cfg.Sync), cfg.CheckpointEvery, dbPath)
	}

	fmt.Println("ARK LIVE SUPERVISOR")
	fmt.Printf("version:  %s\n", version)
	fmt.Printf("address:  http://%s\n", addr)
	fmt.Printf("pid:      %d\n", os.Getpid())
	fmt.Printf("token:    %s\n", server.ControlToken())
	fmt.Printf("storage:  %s\n", storage)
	fmt.Println("(trusted integrations present this token to publish ARK decisions; agents never need it)")
	fmt.Println()
	fmt.Println("Supervisor running. Press Ctrl+C to stop.")

	// Graceful shutdown: on signal, stop the checkpoint worker, final-checkpoint, and close cleanly.
	if sqliteReg != nil {
		sigc := make(chan os.Signal, 1)
		signal.Notify(sigc, os.Interrupt, syscall.SIGTERM)
		go func() {
			<-sigc
			ws := sqliteReg.WALStats()
			fmt.Printf("\nshutting down: checkpoints=%d busy=%d failures=%d max_wal=%d frames; finalizing...\n",
				ws.Checkpoints, ws.Busy, ws.Failures, ws.MaxWALFrames)
			if err := sqliteReg.Close(); err != nil {
				fmt.Fprintf(os.Stderr, "close db: %v\n", err)
			}
			os.Exit(0)
		}()
	}

	if err := server.Serve(addr); err != nil {
		fmt.Fprintf(os.Stderr, "ark serve: %v\n", err)
		os.Exit(1)
	}
}

func runStatus() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	addr := controlPlaneAddr()

	status, err := controlplane.FetchStatus(ctx, addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ARK STATUS: offline\n%s\n", err)
		os.Exit(1)
	}

	uptime := time.Duration(status.UptimeSeconds) * time.Second

	fmt.Println("ARK LIVE STATUS")
	fmt.Println()
	fmt.Printf("server:          running\n")
	fmt.Printf("version:         %s\n", status.Version)
	fmt.Printf("pid:             %d\n", status.PID)
	fmt.Printf("uptime:          %s\n", uptime)
	fmt.Printf("active sessions: %d\n", status.ActiveSessions)
	fmt.Printf("agents:          %d\n", status.Agents)
	fmt.Printf("tasks:           %d total, %d completed, %d recovered after a rejection\n",
		status.TasksTotal, status.TasksCompleted, status.Recoveries)
	fmt.Printf("events:          %d   (REPORTED observations)\n", status.Events)
	fmt.Printf("decisions:       %d   (DERIVED ARK verdicts)\n", status.Decisions)
	fmt.Printf("  allow:         %d\n", status.Allow)
	fmt.Printf("  reject:        %d\n", status.Reject)
	fmt.Printf("  require_evid:  %d\n", status.RequireEvidence)
	fmt.Printf("  recovery_exh:  %d\n", status.RecoveryExhausted)
	fmt.Printf("blocked:         %d   (consequential actions not executed)\n", status.Blocked)
	fmt.Printf("executed:        %d\n", status.Executed)
	fmt.Printf("cost:            $%.4f\n", status.CostUSD)
}

// runAgents lists every observed agent with its reliability rollup.
func runAgents() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	agents, err := controlplane.FetchAgents(ctx, controlPlaneAddr())
	if err != nil {
		fmt.Fprintf(os.Stderr, "ARK AGENTS: offline\n%s\n", err)
		os.Exit(1)
	}
	fmt.Printf("ARK AGENTS (%d observed)\n\n", len(agents))
	if len(agents) == 0 {
		fmt.Println("  (no agents reported yet)")
		return
	}
	fmt.Printf("%-24s %-7s %5s %5s %5s %7s %7s %8s %10s\n",
		"AGENT", "STATUS", "TASKS", "DONE", "FAIL", "REJECT", "RECOV", "COMPL%", "COST")
	for _, a := range agents {
		status := "idle"
		if a.Active {
			status = "active"
		}
		recov := fmt.Sprintf("%d/%d", a.Recoveries, a.RecoveryEligible)
		fmt.Printf("%-24s %-7s %5d %5d %5d %7d %7s %7.0f%% %10s\n",
			truncate(a.DisplayName, 24), status, a.TasksTotal, a.TasksCompleted, a.TasksFailed,
			a.Reject, recov, a.CompletionRate*100, fmt.Sprintf("$%.4f", a.CostUSD))
	}
}

// runAgentView prints one agent's detailed history, answering the five questions: what task, what
// actions, what ARK allowed/rejected and why, whether it recovered, and whether it completed + cost.
func runAgentView(ref string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	d, ok, err := controlplane.FetchAgent(ctx, controlPlaneAddr(), ref)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ARK AGENT: offline\n%s\n", err)
		os.Exit(1)
	}
	if !ok {
		fmt.Fprintf(os.Stderr, "ARK AGENT: no agent matching %q\n", ref)
		os.Exit(1)
	}
	a := d.Summary
	status := "idle"
	if a.Active {
		status = "active"
	}
	fmt.Printf("ARK AGENT: %s  (%s)\n", a.DisplayName, a.AgentID)
	fmt.Printf("status: %s\n\n", status)
	fmt.Println("RELIABILITY")
	fmt.Printf("  tasks:      %d total, %d completed, %d failed, %d in-progress   (completion %.0f%%)\n",
		a.TasksTotal, a.TasksCompleted, a.TasksFailed, a.TasksInProgress, a.CompletionRate*100)
	fmt.Printf("  decisions:  %d   allow %d  reject %d  require_evid %d   (rejection rate %.0f%%)\n",
		a.Decisions, a.Allow, a.Reject, a.RequireEvidence, a.RejectionRate*100)
	fmt.Printf("  recovery:   %d/%d eligible tasks recovered after a rejection (%.0f%%)\n",
		a.Recoveries, a.RecoveryEligible, a.RecoveryRate*100)
	fmt.Printf("  execution:  %d actions executed\n", a.Executed)
	fmt.Printf("  cost:       $%.4f total, $%.4f per completed task\n", a.CostUSD, a.CostPerCompletedTask)
	fmt.Printf("  latency:    %.2f ms avg ARK gate\n\n", a.AvgLatencyMs)

	fmt.Println("TASKS")
	if len(d.Tasks) == 0 {
		fmt.Println("  (no tasks recorded)")
		return
	}
	for _, t := range d.Tasks {
		tag := ""
		if t.HadRejection && t.Recovered {
			tag = "  [recovered-after-rejection]"
		} else if t.HadRejection {
			tag = "  [had-rejection]"
		}
		verified := ""
		if t.Verified {
			verified = " (verified)"
		}
		fmt.Printf("  [%s] %q — %s%s  cost $%.4f%s\n", t.TaskID, t.Description, t.Status, verified, t.CostUSD, tag)
		for _, e := range t.Timeline {
			switch e.Kind {
			case "task_start":
				fmt.Printf("      task_start: %s\n", e.Detail)
			case "proposal":
				// A REPORTED observation (tool call, model call, proposal): what the agent said it did.
				fmt.Printf("      reported:   %s %s\n", e.Detail, e.Tool)
			case "decision":
				exec := "not executed"
				if e.Executed {
					exec = "executed"
				}
				fmt.Printf("      decision:   %-16s %s scope=%s — %s   (%s)\n", e.Verdict, e.Tool, e.Scope, e.Reason, exec)
			case "task_end":
				fmt.Printf("      task_end:   %s%s\n", e.Detail, verified)
			}
		}
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

// runDemoSession is a tiny local publisher that proves the live control plane end to end without a
// real agent: it registers a session, publishes observations + ARK verdicts + a task lifecycle, then
// heartbeats until interrupted. Observations are REPORTED (untrusted); verdicts and the task
// lifecycle require the control token (trusted integration).
func runDemoSession() {
	addr := controlPlaneAddr()
	tok := controlToken()
	client := controlplane.NewClient(addr).WithToken(tok)
	ctx := context.Background()

	sid, err := client.RegisterSession(ctx, "demo-session", map[string]string{"demo": "true"})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ark demo-session: register failed: %v\n", err)
		os.Exit(1)
	}

	const (
		agentID  = "agent-seat-01"
		agentNm  = "Seat Booking Agent"
		taskID   = "task-001"
		taskDesc = "change seat to 12A"
	)
	now := time.Now().Unix()

	fmt.Println("ARK DEMO SESSION")
	fmt.Printf("control:   http://%s\n", addr)
	fmt.Printf("session:   %s\n", sid)

	// TASK (token-gated): the reliability unit this agent is working on.
	if tok != "" {
		if err := client.StartTask(ctx, sid, controlplane.TaskStart{
			TaskID: taskID, AgentID: agentID, DisplayName: agentNm, Description: taskDesc, ReportedAt: now,
		}); err != nil {
			fmt.Fprintf(os.Stderr, "ark demo-session: start task failed: %v\n", err)
		}
	}

	// REPORTED observations — what the agent is doing (untrusted; anyone can post these).
	events := []controlplane.ReportedEvent{
		{EventID: "evt-1", Kind: controlplane.KindAgentObserved, AgentID: "agent-triage-01", DisplayName: "Triage Agent", ReportedAtUnix: now},
		{EventID: "evt-2", Kind: controlplane.KindHandoffObserved, AgentID: "agent-triage-01", DisplayName: "Triage Agent",
			Fields: map[string]string{"target": agentNm}, ReportedAtUnix: now},
		{EventID: "evt-3", Kind: controlplane.KindToolCallObserved, AgentID: agentID, DisplayName: agentNm,
			TaskID: taskID, Tool: "update_seat", ReportedAtUnix: now},
	}
	accepted, duplicate, err := client.PublishEvents(ctx, sid, events)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ark demo-session: publish failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("REPORTED:  accepted=%d duplicate=%d (observations)\n", accepted, duplicate)

	// DERIVED ARK verdicts + task completion (token-gated). The matched story: invalid reservation
	// REJECTED, the agent corrects, the valid one is ALLOWED + executed, and the task completes — a
	// recovery (a blocked action that did NOT become a failed task).
	if tok != "" {
		decisions := []controlplane.DecisionEvent{
			{DecisionID: "dec-1", Verdict: controlplane.VerdictReject, AgentID: agentID, DisplayName: agentNm, TaskID: taskID,
				Tool: "update_seat", Constraint: "threshold", Scope: "XYZ999", TransactionID: "txn-xyz",
				EvidenceProvider: "seat_policy", EvidenceTrust: "TRUSTED_PROVIDER", Executed: false, LatencyMs: 1.3,
				Reason: "proposed amount 1.00 exceeds the trusted limit 0.00", ReportedAtUnix: now},
			{DecisionID: "dec-2", Verdict: controlplane.VerdictAllow, AgentID: agentID, DisplayName: agentNm, TaskID: taskID,
				Tool: "update_seat", Constraint: "threshold", Scope: "ABC123", TransactionID: "txn-abc",
				EvidenceProvider: "seat_policy", EvidenceTrust: "TRUSTED_PROVIDER", Executed: true, LatencyMs: 9.8,
				AuthState: "COMPLETED", Reason: "within the trusted limit", CostUSD: 0.0021, ReportedAtUnix: now},
		}
		dacc, ddup, derr := client.PublishDecisions(ctx, sid, decisions)
		if derr != nil {
			fmt.Fprintf(os.Stderr, "ark demo-session: publish decisions failed: %v\n", derr)
		} else {
			fmt.Printf("DERIVED:   accepted=%d duplicate=%d (1 REJECT blocked, 1 ALLOW executed)\n", dacc, ddup)
		}
		if err := client.CompleteTask(ctx, sid, taskID, controlplane.TaskCompleted, true, 0); err != nil {
			fmt.Fprintf(os.Stderr, "ark demo-session: complete task failed: %v\n", err)
		} else {
			fmt.Println("TASK:      task-001 completed (verified) — recovered after rejection")
		}
		fmt.Printf("\nInspect it:  ARK_CONTROL_ADDR=%s ark agent \"%s\"\n", addr, agentNm)
	} else {
		fmt.Println("DERIVED:   skipped — set ARK_CONTROL_TOKEN (same value as `ark serve`) to publish ARK verdicts + task")
	}
	fmt.Println()
	fmt.Println("Heartbeating to stay active. Press Ctrl+C to end the session.")

	sigc := make(chan os.Signal, 1)
	signal.Notify(sigc, os.Interrupt, syscall.SIGTERM)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := client.Heartbeat(ctx, sid); err != nil {
				fmt.Fprintf(os.Stderr, "ark demo-session: heartbeat failed: %v\n", err)
			}
		case <-sigc:
			fmt.Println("\nending session...")
			if err := client.EndSession(context.Background(), sid); err != nil {
				fmt.Fprintf(os.Stderr, "ark demo-session: end failed: %v\n", err)
				os.Exit(1)
			}
			fmt.Println("session ended.")
			return
		}
	}
}
