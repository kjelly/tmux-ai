#!/usr/bin/env python3
"""Evaluate an Ollama decision model against the System One case files.

Each case's state is sent to /v1/systemone with its questions, as the pr-loop
and issue-loop runners do. Expected labels and reasons stay local. A reply the
runner would reject scores as wrong: a status other than 200, a body its typed
decoder refuses, or for any question a wrong type, a choice outside the
criteria, or a confidence that is not a number in [0,1].

    examples/run-systemone-eval.py --host http://localhost:11434 --model tev1:4b
"""

import argparse
import collections
import json
import math
import os
import pathlib
import time
import urllib.error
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


class JSONObject(list):
    """A decoded JSON object as (key, value) pairs, keeping duplicate keys."""


def reject_constant(name):
    raise ValueError(name)


def field(key):
    # encoding/json matches struct field names case-insensitively.
    key = key.translate({0x17F: "s", 0x212A: "k"})
    return key.lower() if key.isascii() else key


def decode_answer(entry):
    answer = {"type": "", "choice": "", "confidence": None}
    if entry is None:
        return answer
    if not isinstance(entry, JSONObject):
        raise ValueError("invalid response")
    for key, value in entry:
        name = field(key)
        if name in ("type", "choice"):
            if value is None:
                continue
            if not isinstance(value, str):
                raise ValueError("invalid response")
            answer[name] = value
        elif name == "confidence":
            if value is None:
                answer[name] = None
                continue
            if isinstance(value, bool) or not isinstance(value, (int, float)):
                raise ValueError("invalid response")
            try:
                value = float(value)
            except OverflowError:
                raise ValueError("invalid response")
            if not math.isfinite(value):
                raise ValueError("invalid response")
            answer[name] = value
    return answer


def validate(data, questions):
    """Return the answers, or raise ValueError for a reply the runner rejects.

    Mirrors SystemOneClient.ChooseMany in internal/ollama/system_one.go. The
    whole body is decoded as Go's encoding/json decodes it into the runner's
    typed struct, so a wrongly typed field in any answer entry, asked for or
    not, rejects the reply. One invalid answer also rejects the whole reply,
    so none of its questions score.
    """
    if len(data) > MAX_RESPONSE_BYTES:
        raise ValueError("response too large")
    try:
        document = json.loads(data.decode("utf-8", "replace"), object_pairs_hook=JSONObject, parse_constant=reject_constant)
    except (ValueError, RecursionError):
        raise ValueError("invalid response")
    if document is not None and not isinstance(document, JSONObject):
        raise ValueError("invalid response")
    answers = None
    for key, value in document or ():
        if field(key) != "answers":
            continue
        if value is None:
            answers = None
            continue
        if not isinstance(value, JSONObject):
            raise ValueError("invalid response")
        answers = answers or {}
        for name, entry in value:
            answers[name] = decode_answer(entry)
    answers = answers or {}
    for key, question in questions.items():
        answer = answers.get(key) or decode_answer(None)
        if answer["type"] != "choice":
            raise ValueError(f"{key} type is not choice")
        if answer["choice"] not in question["criteria"]:
            raise ValueError(f"{key} choice is not allowed")
        if answer["confidence"] is None or not 0 <= answer["confidence"] <= 1:
            raise ValueError(f"{key} confidence is not a number in [0,1]")
    return answers


def ask(host, model, state, questions, timeout):
    body = json.dumps({"model": model, "state": state, "questions": questions}).encode()
    request = urllib.request.Request(host.rstrip("/") + "/v1/systemone", body, {"Content-Type": "application/json"})
    started = time.monotonic()
    try:
        try:
            with OPENER.open(request, timeout=timeout) as response:
                status, data = response.status, response.read(MAX_RESPONSE_BYTES + 1)
        except urllib.error.HTTPError as err:
            status = err.code
        if status != 200:
            raise ValueError(f"HTTP {status}")
        answers = validate(data, questions)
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
