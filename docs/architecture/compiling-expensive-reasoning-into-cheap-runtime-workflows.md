# Design Note: Compiling Expensive Reasoning into Cheap Runtime Workflows

## 1. Core idea

The architecture starts from a simple observation:

> **LLMs should not repeatedly reason about decisions that can be learned, represented, selected, and executed more cheaply.**

The original Bindery/game setup exposes this particularly clearly. A capable model can inspect a game state and invent a good strategy, but repeatedly asking that model to reconsider the entire world, reconstruct the same strategic possibilities, and emit another complete plan is wasteful.

Instead, separate **strategy creation**, **strategy selection**, **strategy adaptation**, and **execution**.

The resulting architecture looks roughly like:

```text
                         OFFLINE / SLOW LOOP
                    ┌──────────────────────────┐
                    │ Expensive reasoning      │
                    │ "Grand strategy"         │
                    │                          │
                    │ - discover strategies    │
                    │ - analyze failures       │
                    │ - derive new policies    │
                    │ - revise old strategies  │
                    └────────────┬─────────────┘
                                 │
                                 ▼
                    ┌──────────────────────────┐
                    │ Strategy / workflow      │
                    │ library                  │
                    │                          │
                    │ structured + versioned   │
                    └────────────┬─────────────┘
                                 │
          RUNTIME / FAST LOOP    │
                                 ▼
State/events ──► rules / classifiers ──► strategy selection
                                            │
                                            ▼
                                    parameterization /
                                      cheap patching
                                            │
                                            ▼
                                   deterministic/simple
                                        execution
                                            │
                                            ▼
                                      observations
                                            │
                         ┌──────────────────┘
                         ▼
                  evaluation / outcome
```

The expensive model therefore becomes increasingly responsible for **improving the system that makes decisions**, rather than making every individual decision itself.

---

## 2. Bindery as the concrete example

For an RTS-like environment, there are four useful levels.

### Grand strategy

This is where expensive reasoning has the highest value.

Examples might include:

- shift from economic expansion to containment;
- recognize that the opponent has changed its economic model;
- abandon an existing strategy because its assumptions no longer hold;
- exploit an unusual map or opponent weakness;
- construct a strategy that does not yet exist in the strategy library.

The large model gets relatively rich context and can perform genuine planning.

But it should be invoked **rarely**.

### Strategy library

Grand-strategy reasoning should leave behind reusable artifacts rather than disappearing into the next context window.

For example:

```yaml
strategy: early_pressure_v3

applicability:
  economy_state: [ahead, neutral]
  enemy_posture: [greedy, exposed]
  map_properties:
    rush_distance: short

parameters:
  attack_timing: 240
  force_threshold: 0.72
  reserve_ratio: 0.20

transitions:
  - when: enemy_defense_strength > threshold
    strategy: economic_containment

  - when: own_economy_damage > threshold
    strategy: defensive_recovery

execution_policy:
  ...
```

The point isn't necessarily this particular schema. The important property is that **the result of expensive reasoning becomes executable knowledge**.

### Runtime selection and adaptation

Rules and cheap classifiers answer questions that do not require generative reasoning:

```text
What state are we in?
What changed?
Which known strategy applies?
Has the strategy stopped fitting?
Is this situation outside the known distribution?
Should we escalate?
```

A cheap model can optionally patch parameters:

```diff
 strategy: early_pressure_v3
-attack_timing: 240
+attack_timing: 275

-reserve_ratio: 0.20
+reserve_ratio: 0.28
```

That is substantially cheaper than regenerating the strategy.

### Execution

Execution should be as boring as possible.

Once the desired policy is known, ordinary code performs the actions. The LLM shouldn't continually decide how to click the metaphorical button if software already knows how to click it.

---

# 3. Rules → classifiers → generation

This suggests a useful hierarchy:

```text
Can ordinary code decide this?
        │
       yes ──► deterministic rule
        │
        no
        ▼
Can this be represented as classification?
        │
       yes ──► classifier
        │
        no
        ▼
Can an existing strategy be parameterized/patched?
        │
       yes ──► cheap model / constrained generation
        │
        no
        ▼
Requires novel reasoning?
        │
       yes
        ▼
   expensive model
```

This is more important than specifically having a "mini brain" and a "big brain."

The initial idea was:

```text
classifier
    ↓
mini brain
    ↓
big brain
    ↓
executor
```

That architecture is valid, but it risks making the mini brain an expensive piece of middleware that exists merely because another abstraction seemed desirable.

A better default is:

```text
rules + classifiers
        ↓
known strategy
        ↓
optional cheap patcher
        ↓
executor

        │ escalation
        ▼

 expensive planner
```

The **mini brain is therefore optional**.

It earns its place where constrained generative adaptation genuinely performs better than classification plus parameters.

---

# 4. The important inversion: generate strategies offline

The strongest optimization from the discussion is not merely substituting a cheaper model.

It is moving reasoning **out of the runtime path altogether**.

Suppose 10,000 games repeatedly contain variants of 30 strategic situations.

The naive architecture performs:

```text
game state → expensive LLM → strategy
```

10,000 times.

Instead, representative games can be explored using capable models:

```text
sample trajectories
       ↓
expensive analysis
       ↓
derive reusable strategic rules
       ↓
validate
       ↓
strategy library
```

Runtime becomes:

```text
observation
     ↓
classifier
     ↓
strategy ID + parameters
     ↓
executor
```

The expensive model is called when evidence suggests that the existing policy space is inadequate.

This is effectively **compilation of model reasoning into reusable policy**.

---

# 5. Escalation becomes a first-class concept

The architecture needs an explicit escape hatch.

Otherwise classifiers will confidently select the least-wrong known strategy forever.

Escalation signals could include:

```text
classifier confidence low
strategy applicability violated
repeated execution failure
unexpected outcome
evaluation deteriorating
novel state detected
large environmental regime change
conflicting classifiers
known strategies exhausted
```

These don't all need LLMs. Many are directly measurable.

The expensive planner receives something closer to:

```yaml
current_strategy: economic_containment_v4

reason_for_escalation:
  type: repeated_policy_failure

evidence:
  - expected_enemy_income: ...
  - observed_enemy_income: ...
  - expected_outcome: ...
  - actual_outcome: ...

recent_strategy_history:
  ...

available_strategies:
  ...

objective:
  ...
```

rather than an enormous replay of everything that has happened.

That also addresses the original context-cost problem: **routing applies to information as well as models**.

---

# 6. Evaluation closes the loop

The system already has a useful property: outcomes need not reduce to win/loss.

An evaluator can assess different objectives:

```text
win probability
resource efficiency
aggressiveness
survivability
novelty
entertainment
adherence to a particular play style
achievement of an experiment objective
```

That gives the architecture a learning signal.

A useful trace becomes:

```text
state
→ detected condition
→ selected strategy
→ strategy patch
→ execution
→ observed outcome
→ evaluator result
```

Over enough executions, this answers a much more useful question than simply "did the big model produce something sensible?"

It answers:

> **Under which circumstances does additional reasoning produce enough marginal improvement to justify its cost?**

Eventually even escalation itself can be learned from these traces.

---

# 7. Generalization to development workflows

The same architecture applies surprisingly well outside games.

Replace:

```text
game state       → development state
strategy         → workflow/policy
game action      → tool/API/repository action
match outcome    → accepted work outcome
```

For example:

```text
dependency update arrives
        ↓
classifier
        ↓
"routine dependency update"
        ↓
known workflow
        ↓
branch
update dependency
run tests
inspect compatibility
generate evidence
open PR
        ↓
acceptance
```

There is little reason for an expensive generalist model to rediscover this workflow every time.

But:

```text
dependency update
        ↓
API disappeared
        ↓
migration isn't represented by known workflow
        ↓
escalate
        ↓
capable reasoning model
        ↓
derive migration workflow
        ↓
execute + evaluate
        ↓
candidate reusable workflow
```

Now the expensive model is solving novelty rather than replaying organizational muscle memory.

---

# 8. The harder problem in real development organizations

This exposes a major difference between Bindery and distributed software development.

In Bindery, the system owns the environment and can observe essentially everything.

An organization does not.

Work occurs across:

```text
IDE / coding agents
Git
GitHub/GitLab
CI/CD
tickets
Slack/Teams
documentation
cloud consoles
Kubernetes
databases
data platforms
human reviews
LLM conversations
MCP/tool calls
local shell sessions
```

Before workflows can be learned, the organization needs to know what work actually occurred.

That makes the **capture layer** potentially more important than the planner.

---

# 9. Stable work traces

The key infrastructure artifact becomes a normalized record of work.

Not:

> "Store every Claude/Codex conversation."

That would couple the system to particular agents, produce enormous amounts of junk, and potentially create an impressive corporate surveillance machine nobody requested.

Instead, capture **semantic work events and artifacts**.

A conceptual record might look like:

```yaml
work_id: ...
actor:
  type: agent
  implementation: ...

intent:
  class: dependency_upgrade
  objective: ...

context_refs:
  - issue: ...
  - repository: ...
  - requirements: ...

actions:
  - tool: git
    operation: inspect
  - tool: editor
    operation: modify
  - tool: test_runner
    operation: validate

artifacts:
  - commit: ...
  - test_result: ...
  - pull_request: ...
  - decision_record: ...

outcome:
  status: accepted
  validation:
    - tests_passed
    - review_approved

workflow_metadata:
  duration: ...
  retries: ...
  escalations: ...
  model_cost: ...
```

Raw telemetry can exist underneath this, but the durable interface should be a stable **work-trace model**.

---

# 10. Capture artifacts, not conversations

This is an important design principle.

The useful facts generally aren't:

```text
The model said X at 13:42.
```

They're:

```text
The actor attempted X.
It used evidence Y.
It produced artifact Z.
Validation V failed.
It changed approach.
Artifact Z2 passed.
A human accepted it.
```

That representation survives:

- model changes;
- agent framework changes;
- prompt changes;
- IDE changes;
- vendor changes.

It also gives the system a chance of reconstructing what actually happened without pretending that natural-language reasoning traces are authoritative records.

---

# 11. Batch workflow discovery

Once normalized traces exist, expensive models become useful again—but in batch.

For example:

```text
               WORK TRACE STORE
                      │
         ┌────────────┴────────────┐
         ▼                         ▼
 deterministic analytics     LLM analysis
         │                         │
         └────────────┬────────────┘
                      ▼
              workflow discovery
                      │
                      ▼
              candidate policies
                      │
                      ▼
             evaluation / review
                      │
                      ▼
              workflow registry
```

A nightly or weekly analysis might discover:

> Across 183 accepted dependency upgrades, agents independently converged on essentially the same seven-stage process.

The system can then propose:

```text
dependency_upgrade/v1
```

as an explicit reusable workflow.

Another cluster might reveal:

> This workflow works for ordinary libraries but fails disproportionately when protobuf schemas change.

That can become either a classifier feature, an exception rule, or a separate workflow.

The organization gradually **extracts operational knowledge from actual work**.

---

# 12. Two learning loops

The generalized architecture therefore has two very different timescales.

### Fast execution loop

```text
event
 ↓
observe
 ↓
classify
 ↓
select workflow
 ↓
parameterize
 ↓
execute
 ↓
validate
 ↓
record trace
```

Optimized for:

- latency;
- cost;
- predictability;
- reproducibility.

### Slow learning loop

```text
many traces
 ↓
cluster/analyze
 ↓
identify repeated behavior
 ↓
reason about successes/failures
 ↓
derive workflow/policy
 ↓
evaluate
 ↓
publish new version
```

Optimized for:

- reasoning quality;
- discovery;
- improvement;
- novelty handling.

The expensive model belongs predominantly here.

---

# 13. A stronger architectural framing

I'd describe the overall system as:

> **A workflow engine that progressively compiles observed agent reasoning and successful work trajectories into cheaper, explicit, reusable execution policies.**

Its layers are approximately:

```text
┌─────────────────────────────────────────────┐
│              LEARNING PLANE                 │
│                                             │
│ expensive reasoning / workflow synthesis    │
│ process mining / evaluation / optimization  │
└──────────────────────┬──────────────────────┘
                       │ publishes
                       ▼
┌─────────────────────────────────────────────┐
│              POLICY PLANE                   │
│                                             │
│ workflow registry                           │
│ strategy schemas                            │
│ applicability / transition / escalation     │
│ versions + provenance                       │
└──────────────────────┬──────────────────────┘
                       │
                       ▼
┌─────────────────────────────────────────────┐
│              DECISION PLANE                 │
│                                             │
│ deterministic rules                         │
│ classifiers                                 │
│ optional cheap constrained models           │
└──────────────────────┬──────────────────────┘
                       │
                       ▼
┌─────────────────────────────────────────────┐
│              EXECUTION PLANE                │
│                                             │
│ tools / agents / APIs / deterministic code  │
└──────────────────────┬──────────────────────┘
                       │ emits
                       ▼
┌─────────────────────────────────────────────┐
│             EVIDENCE PLANE                  │
│                                             │
│ normalized work traces                      │
│ artifacts / outcomes / evaluation           │
│ cost / retries / escalation / acceptance    │
└─────────────────────────────────────────────┘
```

And the evidence plane feeds back into the learning plane.

---

## 14. The design principle underneath it

There is a broader idea here than model cost optimization.

A lot of current agent architecture treats every invocation as though the system has never encountered the problem before:

> Here's the repository, tools, documentation and objective. Think hard.

Your proposed direction asks:

> **What did we have to reason about the first hundred times that we should no longer need to reason about on the hundred-and-first?**

That's the interesting part.

Successful reasoning becomes structured knowledge. Structured knowledge becomes policy. Policy becomes classification and execution. Novelty escapes back upward into reasoning.

So the hierarchy isn't really:

**small model → large model.**

It's:

**execution → learned policy → constrained reasoning → novel reasoning.**

Models are implementation choices inside those layers.

That distinction matters because classifiers may eventually replace small LLMs, rules may replace classifiers, and deterministic workflows may replace entire model interactions without changing the architecture.

The desired direction of travel is therefore:

```text
          novel / uncertain
                 ▲
                 │
        expensive reasoning
                 │
          cheap reasoning
                 │
           classification
                 │
        deterministic policy
                 │
        deterministic action
                 ▼
          known / repetitive
```

**Push work downward whenever evidence shows that doing so preserves outcomes. Pull it upward when novelty, failure, uncertainty, or changing conditions demand reasoning.**

That gives you something stronger than a cheap agent architecture: it gives you an architecture designed to **stop paying for intelligence once the relevant intelligence has already been captured.**
