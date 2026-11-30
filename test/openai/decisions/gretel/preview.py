"""Run the pinned Gretel test documents through a Wingman guard. Requires pyarrow."""

import argparse
import concurrent.futures
import hashlib
import json
import os
from pathlib import Path
import re
import socket
import sqlite3
import time
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen

import pyarrow.parquet as pq


REVISION = "7b844d16738527a04264f50214cb426a4cea0897"
DIGEST = "3cd956d9955170af36ddf48a81b35d87141c306ee208f842ce62c9c3a150c0eb"
RULES = {"people", "health", "financial", "credentials", "government_id"}


def documents(path, columns):
    if hashlib.sha256(path.read_bytes()).hexdigest() != DIGEST:
        raise ValueError("expected Gretel's pinned combined_test Parquet file")
    table = pq.read_table(path, columns=["__index_level_0__", *columns])
    rows = {row["__index_level_0__"]: row for row in table.to_pylist()}
    if len(rows) != table.num_rows:
        raise ValueError("duplicate source IDs in test split")
    return rows


def preview(endpoint, headers, guard, text):
    data = json.dumps({"model": guard, "text": text}).encode()
    request = Request(endpoint, data=data, headers=headers)
    for attempt in range(6):
        delay = 2 ** attempt
        try:
            with urlopen(request, timeout=90) as response:
                result = json.load(response)
            matches = {item["name"]: item["score"] for item in result.get("categories", [])}
            if result["flagged"] != bool(matches) or matches.keys() - RULES:
                raise ValueError("expected the five built-in guard rules")
            return "ok", matches
        except HTTPError as error:
            detail = error.read().decode(errors="replace")
            refusal = re.fullmatch(r'decision model refused guard rule "([a-z_]+)"', detail)
            if refusal:
                return "refused:" + refusal[1], {}
            if error.code in (401, 403, 404) or "insufficient_quota" in detail or "guard not found" in detail:
                raise RuntimeError(f"check guard configuration, credentials or quota (HTTP {error.code})") from None
            if error.code not in (408, 429, 500, 502, 503, 504):
                return f"http_{error.code}", {}
            retry_after = error.headers.get("Retry-After", "")
            if retry_after.replace(".", "", 1).isdigit():
                delay = max(delay, float(retry_after))
            status = f"http_{error.code}"
        except (URLError, TimeoutError, socket.timeout, ConnectionError):
            status = "connection_error"
        if attempt < 5:
            time.sleep(delay)
    return status, {}


def main():
    args = argparse.ArgumentParser(description=__doc__)
    args.add_argument("parquet", type=Path)
    args.add_argument("checkpoint", type=Path, help="SQLite file for this run")
    args.add_argument("--endpoint", default="http://127.0.0.1:8080/v1/guard")
    args.add_argument("--guard", default="dlp")
    args.add_argument("--run-id", required=True, help="identify the model, policy and run")
    args.add_argument("--workers", type=int, default=8)
    options = args.parse_args()
    if options.workers < 1:
        args.error("--workers must be positive")
    docs = documents(options.parquet, ["generated_text"])
    headers = {"Content-Type": "application/json"}
    if token := os.getenv("WINGMAN_API_KEY"):
        headers["Authorization"] = "Bearer " + token

    with sqlite3.connect(options.checkpoint) as db:
        db.execute("CREATE TABLE IF NOT EXISTS run (id INTEGER PRIMARY KEY, settings TEXT NOT NULL)")
        settings = json.dumps([DIGEST, options.run_id, options.endpoint, options.guard])
        db.execute("INSERT OR IGNORE INTO run VALUES (1, ?)", (settings,))
        if db.execute("SELECT settings FROM run WHERE id=1").fetchone()[0] != settings:
            raise ValueError("checkpoint belongs to a different run")
        db.execute("CREATE TABLE IF NOT EXISTS decisions (id INTEGER PRIMARY KEY, status TEXT NOT NULL, matches TEXT NOT NULL)")
        done = {row[0] for row in db.execute("SELECT id FROM decisions WHERE status='ok' OR status LIKE 'refused:%'")}
        remaining = [i for i in docs if i not in done]
        if not remaining:
            print(f"All {len(docs)} rows already evaluated.")
            return
        db.commit()

        def evaluate(i):
            status, matches = preview(options.endpoint, headers, options.guard, docs[i]["generated_text"])
            return i, status, json.dumps(matches, sort_keys=True)

        def record(row):
            db.execute("INSERT OR REPLACE INTO decisions VALUES (?, ?, ?)", row)
            db.commit()

        # Check one real document before submitting a group of requests.
        first = evaluate(remaining[0])
        record(first)
        if first[1] != "ok" and not first[1].startswith("refused:"):
            raise RuntimeError(f"first preview failed ({first[1]})")
        print(f"{len(done) + 1}/{len(docs)} evaluated", flush=True)
        batch_size = options.workers * 8
        with concurrent.futures.ThreadPoolExecutor(max_workers=options.workers) as pool:
            for start in range(1, len(remaining), batch_size):
                batch = remaining[start:start + batch_size]
                futures = [pool.submit(evaluate, i) for i in batch]
                answered = 0
                for future in concurrent.futures.as_completed(futures):
                    row = future.result()
                    record(row)
                    if row[1] == "ok" or row[1].startswith("refused:"):
                        answered += 1
                if not answered:
                    raise SystemExit(f"All {len(batch)} previews failed in this batch. Resume the saved checkpoint when the endpoint is available.")
                print(f"{len(done) + start + len(batch)}/{len(docs)} evaluated", flush=True)
        failures = db.execute(
            "SELECT count(*) FROM decisions WHERE status != 'ok' AND status NOT LIKE 'refused:%'"
        ).fetchone()[0]
        if failures:
            raise SystemExit(f"{failures} previews failed. Resume this checkpoint to retry those documents.")
    print("Finished.", flush=True)


if __name__ == "__main__":
    main()
