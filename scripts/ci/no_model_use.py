#!/usr/bin/env python3
"""Fail when a workflow could make a CI job use a language model.

Nothing a workflow runs may need a model: a live check against one is run by
hand, never by CI. Two things in a workflow file fail the check:

  * a variable named AGENTRY_LIVE_*, the switch of an opt-in live test, other
    than the allowed ones below (the system keychain test needs no model);
  * the name of a model provider's key or endpoint setting, such as
    ANTHROPIC_API_KEY, OPENAI_API_KEY or LLM_TEST_KEY, in a `secrets.` reference,
    an `env:` entry or a script line.

Whole-line and trailing YAML comments are ignored, so a file may say why it
does not set one.

Usage: no_model_use.py [workflow.yaml ...]
With no argument it reads .github/workflows/*.y*ml under the current
directory. Needs python3 only.
"""

import glob
import re
import sys

# Live-test switches a workflow may set: they do not reach a model.
ALLOWED_LIVE = {"AGENTRY_LIVE_KEYCHAIN"}

LIVE = re.compile(r"\bAGENTRY_LIVE_[A-Z0-9_]*")
PROVIDER_KEY = re.compile(
    r"\b(?:"
    r"(?:ANTHROPIC|OPENAI|GEMINI|GOOGLE_GENERATIVE_AI|MISTRAL|COHERE|GROQ|XAI|DEEPSEEK"
    r"|OPENROUTER|TOGETHER|FIREWORKS|PERPLEXITY|TAVILY|EXA|DASHSCOPE|VULTR_INFERENCE)"
    r"_(?:API_|DEV_|AUTH_)?(?:KEY|TOKEN)"
    r"|LLM_TEST_(?:URL|KEY)"
    r"|AGENTRY_LLM_[A-Z0-9_]*"
    r")\b"
)


def code_of(line):
    """The line without a whole-line or trailing YAML comment."""
    stripped = line.lstrip()
    if stripped.startswith("#"):
        return ""
    return re.sub(r"\s#.*$", "", line)


def problems_in(path):
    """Each problem in one workflow file, as `path:line: message`."""
    found = []
    with open(path, encoding="utf-8") as handle:
        for number, line in enumerate(handle, start=1):
            code = code_of(line)
            for name in LIVE.findall(code):
                if name not in ALLOWED_LIVE:
                    found.append(f"{path}:{number}: sets {name}, a live-test switch that reaches a model")
            for name in PROVIDER_KEY.findall(code):
                found.append(f"{path}:{number}: names {name}, a model provider setting")
    return found


def main(argv):
    paths = argv or sorted(glob.glob(".github/workflows/*.y*ml"))
    if not paths:
        print("no workflow files found: run from the repository root")
        return 2
    found = []
    for path in paths:
        found.extend(problems_in(path))
    for problem in found:
        print(problem)
    if found:
        print("a workflow must not use a model: run live model checks by hand")
        return 1
    print(f"ok: {len(paths)} workflow files name no model setting")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
