#!/usr/bin/env python3
"""Evaluate an Ollama decision model against the System One case files.

Each case's state is sent to /v1/systemone with its questions, as the pr-loop
and issue-loop runners do. Expected labels and reasons stay local. A reply the
runner would reject (wrong type, a choice outside the criteria, or a confidence
that is not a number in [0,1] for any question) scores as wrong.

    examples/run-systemone-eval.py --host http://localhost:11434 --model tev1:4b
"""

import argparse
import collections
import json
import os
import pathlib
import time
import urllib.request

HERE = pathlib.Path(__file__).resolve().parent
DEFAULT_FILES = [HERE / "systemone-pane-status-cases.json", HERE / "systemone-loop-advice-cases.json"]


def load_suites(path):
    data = json.loads(pathlib.Path(path).read_text())
    if "suites" in data:
        return data["suites"]
    # The pane status file holds one unnamed suite with a single question.
    return {pathlib.Path(path).stem: {"questions": data["questions"], "cases": data["cases"]}}


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


OPENER = urllib.request.build_opener(NoRedirect)
MAX_RESPONSE_BYTES = 16 << 10


def validate(data, questions):
    """Return the answers, or raise ValueError for a reply the runner rejects.

    Mirrors SystemOneClient.ChooseMany in internal/ollama/system_one.go: one
    invalid answer rejects the whole reply, so none of its questions score.
    """
    if len(data) > MAX_RESPONSE_BYTES:
        raise ValueError("response too large")
    try:
        answers = json.loads(data)["answers"]
    except (ValueError, KeyError, TypeError):
        raise ValueError("invalid response")
    if not isinstance(answers, dict):
        raise ValueError("invalid response")
    for key, question in questions.items():
        answer = answers.get(key)
        if not isinstance(answer, dict):
            raise ValueError(f"missing {key} answer")
        if answer.get("type") != "choice":
            raise ValueError(f"{key} type is not choice")
        choice = answer.get("choice")
        if not isinstance(choice, str) or choice not in question["criteria"]:
            raise ValueError(f"{key} choice is not allowed")
        confidence = answer.get("confidence")
        if isinstance(confidence, bool) or not isinstance(confidence, (int, float)) or not 0 <= confidence <= 1:
            raise ValueError(f"{key} confidence is not a number in [0,1]")
    return answers


def ask(host, model, state, questions, timeout):
    body = json.dumps({"model": model, "state": state, "questions": questions}).encode()
    request = urllib.request.Request(host.rstrip("/") + "/v1/systemone", body, {"Content-Type": "application/json"})
    started = time.monotonic()
    try:
        with OPENER.open(request, timeout=timeout) as response:
            answers = validate(response.read(MAX_RESPONSE_BYTES + 1), questions)
    except ValueError as err:  # the runner would discard this reply
        answers = {key: {"choice": "REJECTED: " + str(err)} for key in questions}
    except Exception as err:  # report the failure as a wrong answer
        answers = {key: {"choice": "ERROR: " + str(err)[:60]} for key in questions}
    return answers, time.monotonic() - started


def group(key):
    # Review cases use one numeric question per finding.
    return "finding" if key.isdigit() else key


def evaluate(name, suite, args):
    rows, latencies = [], []
    for case in suite["cases"]:
        questions = case.get("questions") or suite["questions"]
        expected = case["expected"]
        if isinstance(expected, str):
            expected = {next(iter(questions)): expected}
        for _ in range(args.repeat):
            answers, elapsed = ask(args.host, args.model, case["state"], questions, args.timeout)
            latencies.append(elapsed)
            for key, want in expected.items():
                answer = answers.get(key) or {}
                rows.append((case["id"], key, want, answer.get("choice", "missing"), answer.get("confidence")))
    latencies.sort()
    print(f"\n=== {name}: {len(suite['cases'])} cases, latency p50 {latencies[len(latencies) // 2]:.2f}s max {latencies[-1]:.2f}s")
    total = correct = 0
    for kind in dict.fromkeys(group(row[1]) for row in rows):
        selected = [row for row in rows if group(row[1]) == kind]
        right = [row for row in selected if row[2] == row[3]]
        wrong = [row for row in selected if row[2] != row[3]]
        total, correct = total + len(selected), correct + len(right)
        print(f"[{kind}] {len(right)}/{len(selected)} correct ({100 * len(right) / len(selected):.0f}%)")
        labels = list(dict.fromkeys(row[2] for row in selected))
        if len(labels) <= 8:
            columns = labels + sorted({row[3] for row in selected} - set(labels))
            counts = collections.Counter((row[2], row[3]) for row in selected)
            print("  " + "expected \\ got".ljust(20) + " ".join(column[:12].rjust(12) for column in columns))
            for label in labels:
                print("  " + label.ljust(20) + " ".join(str(counts[(label, column)]).rjust(12) for column in columns))
        for title, subset in (("correct", right), ("wrong", wrong)):
            confidences = [row[4] for row in subset if isinstance(row[4], (int, float))]
            if confidences:
                print(f"  mean confidence when {title}: {sum(confidences) / len(confidences):.2f}")
    misses = collections.OrderedDict()
    for row in rows:
        if row[2] != row[3]:
            misses.setdefault((row[0], row[1], row[2]), []).append(row[3])
    for (case_id, key, want), got in misses.items():
        print(f"  MISS {case_id}[{key}] expected {want}, got {', '.join(dict.fromkeys(got))}")
    return correct, total


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("files", nargs="*", default=DEFAULT_FILES, help="case files (default: both files in examples/)")
    parser.add_argument("--host", default=os.environ.get("OLLAMA_HOST") or "http://localhost:11434")
    parser.add_argument("--model", required=True, help="Ollama decision model, for example tev1:4b")
    parser.add_argument("--repeat", type=int, default=1, help="requests per case")
    parser.add_argument("--timeout", type=float, default=30, help="seconds per request")
    args = parser.parse_args()
    print(f"model {args.model} at {args.host}")
    correct = total = 0
    for path in args.files:
        for name, suite in load_suites(path).items():
            right, count = evaluate(name, suite, args)
            correct, total = correct + right, total + count
    print(f"\ntotal: {correct}/{total} correct")


if __name__ == "__main__":
    main()
