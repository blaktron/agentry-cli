# harness-bench

Measures the harnesses `agentry` runs a QuickAgent on. It has two parts:

- **Replays** play back to the Agentry harness, on a scripted model and with
  no network and no key, what a model server has done to a run: the same
  round of searches made again and again, a refusal, an empty reply, a
  stream that breaks in the middle of a reply. They are tests, and
  `go test ./...` runs them.
- **Live tasks** are given to a model server, several times each, on each
  harness. A run is graded on what it left in its output folder, never on
  how it got there.

```bash
go run ./scripts/harness-bench replays
go run ./scripts/harness-bench run -tasks DIR -out DIR -work DIR [flags]
go run ./scripts/harness-bench report -out DIR [-rerun A,B] [-change BEFORE,AFTER]
go run ./scripts/harness-bench grade TASK.json OUTPUT-FOLDER
```

Run it from the repository's root. Test it with
`go test ./scripts/harness-bench/ ./internal/harnesstest/`.

Every command exits 0 when it did what it was asked, 1 when it could not or
when what it checked failed (a replay that fails, a folder graded as not
finished), and 2 for a command it cannot read. `run` exits 3 when it stopped
at the ceiling.

## Replays

`replays` runs the test `TestReplays` of `internal/harnesstest` and prints a
line for each replay:

- `holds`: the harness does what the replay asks of it.
- `known defect`: the harness does not, and the replay says so itself. The
  lines under it are what the replay saw. In `go test` such a replay is
  skipped, with the same lines.
- `FAILS`: the harness does not do what a replay with no defect asks, or a
  replay carries a defect it does not show. The command then exits 1.

A replay is marked by the `defect` it carries in
`internal/harnesstest/replay_test.go`. A marked replay that shows no defect
is a failure, so a replay is marked only for as long as the harness has the
defect. A replay that does not play out as written, because the test's own
model or tool went wrong, fails too and is never taken for a known defect.

`replays -C DIR` runs them in the repository at `DIR`.

The scripted model (`internal/scriptedmodel`) writes each API's endings from
that API's published reference. None was captured from a running server.

## Live tasks

### The model server

The model, its server and its key come from the environment:

| Variable | |
|---|---|
| `HARNESS_BENCH_MODEL` | the model's name |
| `HARNESS_BENCH_BASE_URL` | the server's address, for a server of your own |
| `HARNESS_BENCH_KEY` | the key |
| `HARNESS_BENCH_KEY_ENV` | the name of another variable that holds the key |
| `HARNESS_BENCH_PROVIDER` | the provider, as `agentry setup --provider` names it; `custom` when unset |
| `HARNESS_BENCH_CONTEXT_WINDOW` | the model's context window in tokens, when the server does not say |

The address and the key are in nothing the bench writes to `-out` or prints.
The runs' own folders under `-work` do hold the address, in each run's
policy and receipts, so keep `-work` to yourself. A row that would hold the
address or the key is not written, and the bench stops.

A **hosted model** is one paid for by its tokens: any provider but `custom`,
and a `custom` server at a public address or one the bench cannot read. The
bench does not start a run on one without `-ceiling-usd`. The ceiling is the
most that all the rows in `-out` may have cost, those of earlier commands
too. Each run is given what is left of it as its cost limit, and no run is
started once it is spent (exit 3). The bench also stops when it can no
longer hold the ceiling: when a run reports tokens and no cost, or ends
with no result to read a cost from.

A server of your own is one at a loopback, private, link-local or shared
address, at `localhost`, or at a name with no dot or one ending in
`.localhost`, `.local`, `.lan`, `.internal`, `.home.arpa` or `.ts.net`. The
bench goes by the address alone. It cannot know that such a server passes
its requests on to a hosted model, so give a ceiling when yours does.

### Tasks

A task is a JSON file. `-tasks` names one, or a folder of them.

```json
{
  "name": "advisories",
  "run": ["--local", "{dir}/advisory-audit", "--allow-unsigned", "--file", "{dir}/tree"],
  "task": "Audit every lockfile; call out anything critical or high first.",
  "timeoutSeconds": 3600,
  "grade": {
    "report": "reports/*.md",
    "files": ["reports/*.pdf"],
    "names": [{"label": "vulnerable packages", "file": "advisories.names", "atLeast": 60}],
    "patterns": ["(?i)\\bcritical\\b"],
    "checklistDone": true
  }
}
```

- `run` is the arguments of `agentry run` that say what runs and what it is
  given. `{dir}` is the folder the task file is in. The bench adds the
  policy, the adapter, the output folder and the limits, and refuses a task
  that sets one of them.
- `task` is the task's text. Without it the QuickAgent's own instruction
  runs.
- `grade` is what a finished run leaves. A run is **finished** when it
  exited 0 and every check passes:
  - `report`: at least one file matches and holds something (`reports/*.md`
    when unset). The checks below read these files.
  - `files`: each pattern matches a file.
  - `names`: the reports name at least `atLeast` of the names, given inline
    as `names` or one a line in `file`. A name counts where it stands alone:
    `ms` is named by `ms@0.7.1` and not by `forms`, `ms-utils` or
    `node_modules/ms`.
  - `patterns`: each regular expression matches the reports.
  - `checklistDone`: the run kept a checklist and ended with none of its
    steps open.

A task's name, a set's and a harness's are letters, digits, dots and dashes,
64 at most, starting with a letter or a digit.

No check asks a model anything, and the same folder always gets the same
grade. `grade TASK.json FOLDER` grades one output folder by hand and prints
each check. It takes the run's exit code from the folder's `result.json`,
and as 0 when the folder has none.

`tasks/` holds two tasks; see "The tasks kept here" below.

### Running

```bash
export HARNESS_BENCH_MODEL=... HARNESS_BENCH_BASE_URL=... HARNESS_BENCH_KEY=...
go run ./scripts/harness-bench run -tasks scripts/harness-bench/tasks -out bench/ -work work/ -trials 5
go run ./scripts/harness-bench run -tasks scripts/harness-bench/tasks -out bench/ -work work/ -trials 5 -set 2
go run ./scripts/harness-bench report -out bench/ -rerun 1,2
```

| Flag | Default | |
|---|---|---|
| `-tasks` | | task files and folders of them, separated by commas |
| `-out` | | the folder the results are kept in |
| `-work` | | the folder the runs are made in |
| `-harness` | `agentry-harness,docker-agent` | the harnesses, by adapter name |
| `-trials` | `5` | how many times each task runs on each harness |
| `-set` | `1` | this set's name |
| `-ceiling-usd` | none | the most the runs may cost |
| `-agentry` | `agentry` | the `agentry` to measure |

For each harness the bench writes a policy with `agentry setup`, in a runner
home of its own under `-work`, so neither harness uses what the other built,
and with a configuration folder of its own, so no run uses your saved models
or sign-in. The runs do use your container engine and its settings. The trials go round the tasks and the
harnesses in turn, one run at a time, so a server that slows over the hours
slows every harness alike.

Every trial is one line of `results.jsonl` in `-out`. Running the same
command again makes only the trials that file does not hold, so a stopped
bench goes on where it stopped, and a higher `-trials` adds trials.

A **set** is one pass over the tasks. Make a second set with nothing changed
to learn how much two passes differ by themselves, and name the pair to
`report` as `-rerun`. To measure a change to a harness, make a set before
it and a set after it, with the changed build as `-agentry`, and name that
pair as `-change`.

### Reading the table

`report` prints, for each set, a row for each task on each harness:

- **finished**: the trials that finished, of those made. **every time** says
  whether all did. A task that finishes four times in five is not one a
  person can rely on, which the count alone hides.
- **wall time**, **model requests**, **tool calls**: the median trial.
  Requests are counted from the run's own events, and read `not counted`
  where they hold none. A wall time reads `not timed` when no trial
  reported one.
- **fresh input**, **cached input**, **cache writes**, **output**, **US$**:
  what all of the row's trials used, the unfinished ones too, divided by the
  trials that finished. This is what one finished task cost. Fresh input is
  the input the server read neither from its cache nor into it. Cached input
  reads `not stated` when the harness or the server said nothing of the
  cache, which is not the same as none. All five read `none finished` when
  no trial did, since there is then nothing to divide by.

Under each set, a line for each harness counts the tasks that finished at
least once and those that finished every time.

With `-rerun A,B` the report then shows how far set B is from set A for
each task and harness: the finished share in points of a hundred, and the
median wall time and tokens of a trial in percent. Nothing changed between
the two sets, so the largest of each is that harness's **noise floor**.

With `-change BEFORE,AFTER` it shows the same three figures for the set made
after a change against the set made before it, each marked like the
harnesses' below.

Last, each pair of harnesses is set against each other over the sets of the
rerun together. A difference no larger than the noise floor is marked
`(noise)`: the bench cannot tell it from two passes of the same harness. One
marked `(more than noise)` is larger than anything the rerun showed. With
five trials the finished share moves in steps of twenty points, so a
difference of one trial is rarely more than noise. Without `-rerun` the
harnesses are set against each other over every set there is, no difference
is marked, and none should be read as a result. A figure reads `no figure`
when one side has nothing to take it from, and `the same` when it rounds to
no difference.

### The tasks kept here

`tasks/` holds two tasks. Each runs a published code-audit QuickAgent, at a
fixed version, on [OWASP NodeGoat](https://github.com/OWASP/NodeGoat) at
commit `c5cb68a7084e4ae7dcc60e6a98768720a81841e8`. NodeGoat is an application
written to be vulnerable, and that commit does not change, so what a good
report holds is known before any run.

| Task | QuickAgent | A finished run left |
|---|---|---|
| `reachability-audit` | `blaktron/vuln-reachability-audit@0.13.0` | a Markdown report and a PDF; the commit; all 8 of the vulnerable direct dependencies and at least 10 of the 83 vulnerable packages by name; a verdict; at least one place in the source as `path:line` |
| `applicability-check` | `blaktron/vulnerability-applicability-check@0.2.0`, asked about `npm marked 0.3.5` | a Markdown report and `applicability.json`; at least 4 of the package's 6 advisories by id; the version; where the server loads the package (`server.js`) and where a page calls it (`memos.html`), each as `path:line` |

Both are long tasks: the QuickAgent reads a repository of about a hundred
files, queries an advisory database for the packages it finds and writes
its report at the end, over many model requests. A run needs the
container engine, the registry at `secureagentry.net` to fetch the
QuickAgent from, and the hosts the QuickAgent itself names (the repository's
and the advisory database's).

`tasks/nodegoat-vulnerable.names` is the 83 package names for which
[OSV](https://osv.dev) lists an advisory against a version in NodeGoat's
lockfile at that commit; the 8 direct ones are those `package.json` itself
names. The advisory ids of `marked` 0.3.5 are from the same query. Some of
the 83 are ordinary words (`debug`, `request`, `send`), which a report can
hold without having found the package, so the count is a floor a report
has to clear and not a measure of how much it found. An advisory database
grows: a report may name packages and ids the lists do not hold, and no
check counts against it for that.

The thresholds were set before any run was graded with them, and they are
low on purpose: a task is finished when the report is usable, and how much
more it found is for a person to read in the reports the bench leaves
under `-work`.

`testdata/kept/<task>/good` and `.../bad` are, for each task, a result that
finishes it and one that does not. They are written by hand to exercise the
grader, and are not what any model wrote. The tests grade both, so a change
to a task file or to the grader that moves either one fails.
