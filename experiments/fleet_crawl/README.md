# Fleet crawl

Runs N agents at once through the full path — SDK trace, bridge, supervision kernel, control
plane — and checks that `ark agents` agrees with what the harness itself saw. See the docstring in
[run.py](run.py) for the workload and the commands.

## What has been run

| date | brain | agents x tickets | result |
|---|---|---|---|
| 2026-12-09 | scripted, supervision on | 10 x 5 | 50/50 traces fully reported; fleet view matched the harness (tasks, completions, blocked actions, cost); 29 over-limit refunds refused, 0 paid |
| 2026-12-09 | scripted, supervision off | 10 x 5 | 50/50 traces fully reported; fleet view matched; 25 over-limit refunds paid |

Both rows used **scripted agents**. They show the plumbing works with ten agents reporting
concurrently. They are not evidence about real agents or about ARK's value: the scripted agent
always asks for the ticket amount, so the over-limit rate is set by the ticket mix, not by any
model's behaviour.

## Not run yet

`--brain openai` (a real model, needs `OPENAI_API_KEY`, costs money). That is the run that turns
this from a plumbing check into evidence. Commit its `runs/*.jsonl` log with the result.

## Found while building this

- The fleet view counts a "recovery" only when a rejection is followed by an executed ALLOW. An
  agent that is refused and then correctly escalates completes its task, but shows as `0/N`
  recovered. Correct escalation after a refusal needs its own column.
- Scripted runs report $0 spend because no model is called; cost reporting is exercised by the
  SDK tests, not by this harness, until a real-model run is made.
