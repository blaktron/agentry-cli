"""Writes the size fixtures: conversations of file reads whose every request
and reply is counted by the o200k_base tokenizer. A request's count is the
system prompt's tokens plus, for each part, the tokens of its text, name and
arguments and 4 for its framing.

    python3 count.py <this repository> <a checkout whose docs/ holds the prose> <output folder>

It needs tiktoken (pip install tiktoken)."""
import json, re, sys
import tiktoken

enc = tiktoken.get_encoding("o200k_base")
tok = lambda s: len(enc.encode(s)) if s else 0
FRAME = 4

cli, core, out = sys.argv[1], sys.argv[2], sys.argv[3]

SYSTEM = ("You are an agent that works in a folder of files through the tools you are given. "
          "Read what the task needs before you change anything, say what you found in plain words, "
          "and stop when the task is done. Do not guess at a file's contents: read it. "
          "When a tool fails, say how, and try another way once before you report the failure.")


def prose(path, most=6000):
    text, keep, fence = open(path).read(), [], False
    for line in text.splitlines():
        if line.startswith("```"):
            fence = not fence
            continue
        if not fence:
            keep.append(line)
    s = re.sub(r"\n{3,}", "\n\n", "\n".join(keep)).strip()
    return s[:most].rsplit("\n", 1)[0]


def code(path, most=9000):
    s = open(path).read()
    return s[:most].rsplit("\n", 1)[0]


def conversation(task, reads):
    rounds, parts = [], [("user", {"text": task})]
    for i, (path, body) in enumerate(reads):
        reply = {"text": f"Next I read {path}.", "id": f"call-{i+1}", "name": "fs_read",
                 "arguments": json.dumps({"path": path})}
        rounds.append({"say": reply["text"], "path": path, "result": body})
    # Each round's request is everything before its reply.
    counted = []
    msgs = [{"text": task}]
    for r in rounds:
        inp = tok(SYSTEM) + sum(tok(p.get("text")) + tok(p.get("name")) + tok(p.get("arguments")) + FRAME for p in msgs)
        reply = [{"text": r["say"]}, {"name": "fs_read", "arguments": json.dumps({"path": r["path"]})}]
        outp = sum(tok(p.get("text")) + tok(p.get("name")) + tok(p.get("arguments")) + FRAME for p in reply)
        counted.append({"input": inp, "output": outp})
        msgs += reply + [{"text": r["result"]}]
    return {"system": SYSTEM, "task": task,
            "rounds": [dict(r, **c) for r, c in zip(rounds, counted)]}


code_files = ["retry.go", "calls.go", "loop.go", "context.go", "harness.go", "proto/proto.go", "llm/anthropic.go", "llm/gemini.go"]
prose_files = ["trust.md", "knowledge.md", "desktop.md", "voice.md", "model-input.md", "managed-settings.md", "remote-runhosts.md", "api-conventions.md"]
C = [(f"runnerimage/harness/{f}", code(f"{cli}/runnerimage/harness/{f}")) for f in code_files]
P = [(f"docs/{f}", prose(f"{core}/docs/{f}")) for f in prose_files]

convs = {
    "code": conversation("Find where a failed model request is sent again, and say how long it waits.", C),
    "prose": conversation("Read the product's documentation and say what it says about trust and knowledge.", P),
    "mixed": conversation("Read the documentation, then the code, and say where they disagree.", P[:4] + C[:4]),
}
for name, c in convs.items():
    c["tokenizer"] = "o200k_base"
    with open(f"{out}/{name}.json", "w") as f:
        json.dump(c, f, indent=1, ensure_ascii=False)
        f.write("\n")
    total = sum(len(r["result"]) for r in c["rounds"])
    print(name, len(c["rounds"]), "rounds", total, "bytes", [r["input"] for r in c["rounds"]])
