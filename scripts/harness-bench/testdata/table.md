## Set 1

Wall time, model requests and tool calls are a trial's median. Tokens and US$ are what all of a row's trials used,
the unfinished ones too, over the trials that finished: what one finished task cost.

| task | harness | finished | every time | wall time | model requests | tool calls | fresh input | cached input | cache writes | output | US$ |
|---|---|---|---|---|---|---|---|---|---|---|---|
| advisories | agentry-harness | 5 of 5 | yes | 4 min 03 s | 20 | 19 | 103k | 300k | 0 | 9.0k | 0 |
| advisories | docker-agent | 4 of 5 | no | 5 min 23 s | 26 | 25 | 529k | 125k | 0 | 12k | 0 |
| licenses | agentry-harness | 5 of 5 | yes | 95.0 s | 9 | 8 | 20k | 60k | 0 | 3.0k | 0 |
| licenses | docker-agent | 5 of 5 | yes | 1 min 50 s | 9 | 8 | 62k | 20k | 0 | 3.1k | 0 |
| reachability | docker-agent | 0 of 1 | no | 30 min 00 s | not counted | 139 | none finished | not stated | none finished | none finished | none finished |

- agentry-harness: 2 of 2 tasks finished at least once, 2 of 2 every time; 10 of 10 trials finished.
- docker-agent: 2 of 3 tasks finished at least once, 1 of 3 every time; 9 of 11 trials finished.

## Set 2

Wall time, model requests and tool calls are a trial's median. Tokens and US$ are what all of a row's trials used,
the unfinished ones too, over the trials that finished: what one finished task cost.

| task | harness | finished | every time | wall time | model requests | tool calls | fresh input | cached input | cache writes | output | US$ |
|---|---|---|---|---|---|---|---|---|---|---|---|
| advisories | agentry-harness | 4 of 5 | no | 4 min 13 s | 21 | 20 | 141k | 375k | 0 | 11k | 0 |
| advisories | docker-agent | 4 of 5 | no | 5 min 03 s | 25 | 24 | 504k | 125k | 0 | 12k | 0 |
| licenses | agentry-harness | 5 of 5 | yes | 99.0 s | 9 | 8 | 20k | 60k | 0 | 3.0k | 0 |
| licenses | docker-agent | 5 of 5 | yes | 1 min 48 s | 9 | 8 | 61k | 20k | 0 | 3.0k | 0 |

- agentry-harness: 2 of 2 tasks finished at least once, 1 of 2 every time; 9 of 10 trials finished.
- docker-agent: 2 of 2 tasks finished at least once, 1 of 2 every time; 9 of 10 trials finished.

## The rerun: set 2 against set 1

Nothing changed between these two sets, so what differs is noise.

| task | harness | finished | wall time | tokens a trial |
|---|---|---|---|---|
| advisories | agentry-harness | -20 points | +4% | +2% |
| advisories | docker-agent | the same | -6% | -4% |
| licenses | agentry-harness | the same | +4% | +1% |
| licenses | docker-agent | the same | -2% | -1% |

- agentry-harness, noise floor: 20 points finished, 4% wall time, 2% tokens a trial.
- docker-agent, noise floor: 0 points finished, 6% wall time, 4% tokens a trial.

## docker-agent against agentry-harness, over sets 1 and 2

A difference no larger than the rerun's is marked as noise.

| task | finished | wall time | tokens a trial |
|---|---|---|---|
| advisories | -10 points (noise) | +26% (more than noise) | +25% (more than noise) |
| licenses | the same (noise) | +12% (more than noise) | +2% (noise) |

