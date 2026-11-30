"""Score a completed Gretel checkpoint and export its document-level decisions."""

import argparse
from collections import Counter, defaultdict
import csv
from dataclasses import dataclass
import gzip
import hashlib
import json
from pathlib import Path
import sqlite3

from preview import DIGEST, REVISION, documents


LABELS = {
    "credentials": {"account_pin", "api_key", "password"},
    "financial": {"bban", "credit_card_number", "iban"},
    "government_id": {"driver_license_number", "passport_number", "ssn"},
}


@dataclass
class Case:
    source_id: int
    language: str
    labels: set
    expected: set
    status: str
    matches: dict

    def decision(self, rule):
        if self.status == "ok":
            return rule in self.matches
        return None


def compare(pairs):
    counts = {"matched": 0, "missed": 0, "extra": 0, "clear": 0,
              "positive_no_decision": 0, "negative_no_decision": 0}
    for expected, actual in pairs:
        if actual is None:
            key = "positive_no_decision" if expected else "negative_no_decision"
        elif expected:
            key = "matched" if actual else "missed"
        else:
            key = "extra" if actual else "clear"
        counts[key] += 1
    return counts


def metrics(cases):
    return {
        "documents": len(cases),
        "status": dict(Counter(c.status for c in cases)),
        "flagged": sum(bool(c.matches) for c in cases),
        "flags_by_rule": dict(Counter(rule for c in cases for rule in c.matches)),
        "vs_annotations": {
            rule: compare((rule in c.expected, c.decision(rule)) for c in cases)
            for rule in LABELS
        },
    }


def read_people_audit(docs, filename, seed, per_language, exclude=()):
    # Add two documents with multiple annotated name strings to each language sample.
    groups = defaultdict(list)
    for i, doc in docs.items():
        if i not in exclude:
            groups[doc["language"]].append(i)
    selected = {}
    for group in groups.values():
        ordered = sorted(group, key=lambda i: hashlib.sha256(f"{seed}:{i}".encode()).digest())
        selected.update((i, "language_sample") for i in ordered[:per_language])
        extra = 0
        for i in ordered[per_language:]:
            doc = docs[i]
            text = doc["generated_text"]
            names = {text[s["start"]:s["end"]].strip().casefold()
                     for s in json.loads(doc["pii_spans"]) if s["label"] == "name"}
            if len(names) >= 2:
                selected[i] = "multiple_name_strings"
                extra += 1
                if extra == 2:
                    break
    with Path(__file__).with_name(filename).open() as f:
        rows = list(csv.DictReader(f))
    audit = {int(row["source_id"]): row["expected_people"] for row in rows}
    if len(rows) != len(audit) or audit.keys() != selected.keys() or set(audit.values()) - {"yes", "no", "uncertain"}:
        raise ValueError("people review does not match the selected documents")
    return audit, selected


def people_metrics(cases, audit, strata):
    reviewed = [c for c in cases if c.source_id in audit]

    def counts(group):
        return compare((audit[c.source_id] == "yes", c.decision("people"))
                       for c in group if audit[c.source_id] != "uncertain")

    return {
        "reviewed": len(reviewed),
        "uncertain": sorted(i for i, value in audit.items() if value == "uncertain"),
        "scored": counts(reviewed),
        "by_stratum": {stratum: counts([c for c in reviewed if strata[c.source_id] == stratum])
                       for stratum in sorted(set(strata.values()))},
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("parquet", type=Path)
    parser.add_argument("checkpoint", type=Path)
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    docs = documents(args.parquet, ["language", "pii_spans", "generated_text"])
    with sqlite3.connect(args.checkpoint.resolve().as_uri() + "?mode=ro", uri=True) as db:
        digest, run_id, _, guard = json.loads(db.execute("SELECT settings FROM run WHERE id=1").fetchone()[0])
        results = {i: (status, json.loads(matches))
                   for i, status, matches in db.execute("SELECT id, status, matches FROM decisions")}
    if digest != DIGEST or results.keys() != docs.keys():
        raise ValueError("expected exactly one checkpoint result for every pinned document")

    audit, strata = read_people_audit(docs, "people_audit.csv", "wingman-people-audit-v1", 6)
    validation, validation_strata = read_people_audit(
        docs, "people_validation.csv", "wingman-people-validation-v1", 2, exclude=audit
    )
    cases = []
    by_language = defaultdict(list)
    for i, doc in docs.items():
        labels = {s["label"] for s in json.loads(doc["pii_spans"])}
        expected = {rule for rule, tags in LABELS.items() if labels & tags}
        status, matches = results[i]
        case = Case(i, doc["language"], labels, expected, status, matches)
        cases.append(case)
        by_language[case.language].append(case)

    report = {
        "dataset": "gretelai/synthetic_pii_finance_multilingual",
        "split": "combined_test", "revision": REVISION, "file_sha256": DIGEST,
        "run_id": run_id, "guard": guard,
        "reference_labels": {key: sorted(values) for key, values in LABELS.items()},
        "overall": metrics(cases),
        "positive_documents_by_label": {},
        "by_language": {lang: metrics(group) for lang, group in sorted(by_language.items())},
        "people_audit": people_metrics(cases, audit, strata),
        "people_validation": people_metrics(cases, validation, validation_strata),
    }
    for rule, labels in LABELS.items():
        for label in sorted(labels):
            counts = Counter(c.decision(rule) for c in cases if label in c.labels)
            report["positive_documents_by_label"][label] = {
                "matched": counts[True], "missed": counts[False], "no_decision": counts[None],
            }

    args.output.mkdir(parents=True, exist_ok=True)
    with gzip.open(args.output / "decisions.csv.gz", "wt", encoding="utf-8", newline="") as f:
        writer = csv.writer(f)
        writer.writerow(["source_id", "language", "status", "annotated_rules", "flagged_rules", "matched_scores",
                         "people_review", "people_validation"])
        for c in sorted(cases, key=lambda c: c.source_id):
            writer.writerow([c.source_id, c.language, c.status, "|".join(sorted(c.expected)),
                             "|".join(sorted(c.matches)), json.dumps(c.matches, sort_keys=True),
                             audit.get(c.source_id, ""), validation.get(c.source_id, "")])
    (args.output / "summary.json").write_text(json.dumps(report, indent=2, ensure_ascii=False) + "\n")
    print(json.dumps({k: report[k] for k in ("overall", "people_audit", "people_validation")}, indent=2))


if __name__ == "__main__":
    main()
