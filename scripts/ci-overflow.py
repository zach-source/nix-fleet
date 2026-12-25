#!/usr/bin/env python3
"""How many fleet-eligible CI job minutes ran on Depot. Read-only (GitHub API via gh).

  ci-overflow.py fetch ORG FIRST_DAY LAST_DAY jobs.jsonl     # days are YYYY-MM-DD, UTC
  ci-overflow.py report jobs.jsonl FROM TO                   # ISO prefixes, TO excluded
  ci-overflow.py self-test

Overflow = D / (F + D), in minutes of jobs that started in [FROM, TO). F ran on a
fleet* label. D ran on an amd64 depot* label, and the same repository, workflow and
job name (numbers ignored) ran on the fleet at least once in the file. Other Depot
jobs are pinned there and do not count.

ponytail: a job pinned to Depot after it ran on the fleet still counts, so use a
file whose days share one routing. A re-run of a run created before FIRST_DAY is
missed.
"""
import bisect, collections, json, os, re, subprocess, sys, time
from concurrent.futures import ThreadPoolExecutor
from datetime import date, datetime, timedelta


def gh(*args):
    attempt = 0
    while attempt < 5:
        r = subprocess.run(["gh", *args], capture_output=True, text=True)
        if r.returncode == 0:
            return r.stdout
        if "rate limit" in r.stderr:  # shared by everything that uses the token
            print("rate limited, waiting 5 min", file=sys.stderr)
            time.sleep(300)
        else:
            time.sleep(2 ** attempt)
            attempt += 1
    sys.exit(f"gh {' '.join(args)}: {r.stderr[:300]}")


def get(path, page=1):
    return json.loads(gh("api", f"{path}&per_page=100&page={page}"))


def pages(path, key, d=None):
    d, page = d or get(path), 1
    while True:
        yield from d[key]
        if len(d[key]) < 100:
            return
        page += 1
        d = get(path, page)


def fetch(org, first, last, out):
    repos = gh("repo", "list", org, "--limit", "1000", "--json", "nameWithOwner",
               "--jq", ".[].nameWithOwner").split()
    day, end = date.fromisoformat(first), date.fromisoformat(last)
    whole, slices = f"{first}..{last}", []
    while day <= end:
        slices += [f"{day}T{h:02}:00:00Z..{day}T{h + 2:02}:59:59Z" for h in range(0, 24, 3)]
        day += timedelta(1)

    def runs(repo):
        path = f"repos/{repo}/actions/runs?created="
        d = get(path + whole)
        if d["total_count"] <= 1000:  # the API returns no more than this for a filter
            return [(repo, r["id"]) for r in pages(path + whole, "workflow_runs", d)]
        found = []
        for s in slices:
            d = get(path + s)
            if d["total_count"] > 1000:
                sys.exit(f"{repo}: more than 1000 runs in {s}, use shorter slices")
            found += [(repo, r["id"]) for r in pages(path + s, "workflow_runs", d)]
        return found

    def jobs(run):
        repo, run_id = run
        keys = ("id", "name", "workflow_name", "labels", "runner_name", "conclusion",
                "created_at", "started_at", "completed_at", "steps")
        return [{k: j[k] for k in keys} | {"repo": repo}
                for j in pages(f"repos/{repo}/actions/runs/{run_id}/jobs?filter=all", "jobs")]

    with ThreadPoolExecutor(8) as pool:
        found = [r for rs in pool.map(runs, repos) for r in rs]
        print(f"{len(found)} runs in {len(repos)} repositories", file=sys.stderr)
        with open(out + ".part", "w") as f:
            for js in pool.map(jobs, found):
                f.writelines(json.dumps(j) + "\n" for j in js)
    os.replace(out + ".part", out)  # a stopped fetch leaves no file to report on


def seconds(a, b):
    return max(0.0, (datetime.fromisoformat(b) - datetime.fromisoformat(a)).total_seconds())


def key(j):
    return j["repo"], j["workflow_name"], re.sub(r"\d+", "N", j["name"])


def pct(values, p):
    v = sorted(values)
    return v[min(len(v) - 1, int(p * len(v)))] if v else 0


def analyze(jobs, start, stop):
    jobs = [j for j in {j["id"]: j for j in jobs}.values()
            if j["runner_name"] and j["completed_at"] and j["conclusion"] != "skipped"]
    for j in jobs:
        label = (j["labels"] or [""])[0]
        j["pool"] = ("fleet" if label.startswith("fleet") else
                     "depot" if label.startswith("depot") and "-arm" not in label else "other")
        j["min"] = seconds(j["started_at"], j["completed_at"]) / 60
    fleet = [j for j in jobs if j["pool"] == "fleet"]
    on_fleet = {key(j) for j in fleet}
    window = [j for j in jobs if start <= j["started_at"] < stop]
    f = [j for j in window if j["pool"] == "fleet"]
    d = [j for j in window if j["pool"] == "depot" and key(j) in on_fleet]
    begun = sorted(j["started_at"] for j in fleet)
    ended = sorted(j["completed_at"] for j in fleet)
    for j in d:  # fleet jobs that ran when GitHub queued this one
        j["load"] = bisect.bisect_right(begun, j["created_at"]) - bisect.bisect_right(ended, j["created_at"])
    return f, d


def report(jobs, start, stop):
    f, d = analyze(jobs, start, stop)
    fm, dm = sum(j["min"] for j in f), sum(j["min"] for j in d)
    if not fm + dm:
        sys.exit("no fleet-eligible jobs in the window")
    print(f"window {start} .. {stop}")
    print(f"overflow {100 * dm / (fm + dm):.1f}%  ({dm:.0f} of {fm + dm:.0f} eligible min)")
    for limit in (40, 55, 64, 75):
        x = sum(j["min"] for j in d if j["load"] < limit)
        print(f"  overflow min queued with fewer than {limit} fleet jobs running: {x:.0f}")
    for name, group in (("fleet", f), ("depot overflow", d)):
        queue = [seconds(j["created_at"], j["started_at"]) for j in group]
        run = [j["min"] for j in group]
        print(f"{name}: jobs {len(group)}; queue s p50/p95/p99 "
              + "/".join(f"{pct(queue, p):.0f}" for p in (.5, .95, .99))
              + "; run min p50/p95 " + "/".join(f"{pct(run, p):.1f}" for p in (.5, .95)))
    by = collections.defaultdict(lambda: {"fleet": [], "depot": []})
    for j in f + d:
        by[key(j)][j["pool"]].append(j)
    print("top jobs by eligible minutes (successful runs: median minutes; slowest fleet steps in s)")
    for k, g in sorted(by.items(), key=lambda x: -sum(j["min"] for p in x[1].values() for j in p))[:10]:
        ok = {p: [j for j in v if j["conclusion"] == "success"] for p, v in g.items()}
        med = {p: pct([j["min"] for j in v], .5) for p, v in ok.items()}
        print(f"  {sum(j['min'] for p in g.values() for j in p):7.0f}  {' / '.join(k)}: "
              f"fleet {med['fleet']:.1f} (n={len(ok['fleet'])}), depot {med['depot']:.1f} (n={len(ok['depot'])})")
        steps = collections.defaultdict(lambda: {"fleet": [], "depot": []})
        for p, v in ok.items():
            for j in v:
                for s in j.get("steps") or []:
                    if s["started_at"] and s["completed_at"]:
                        steps[s["name"]][p].append(seconds(s["started_at"], s["completed_at"]))
        for n, s in sorted(steps.items(), key=lambda x: -pct(x[1]["fleet"], .5))[:2]:
            print(f"           step {n[:60]}: fleet {pct(s['fleet'], .5):.0f}, depot {pct(s['depot'], .5):.0f}")


def self_test():
    def job(i, label, name="t (1)", created="2026-01-01T00:00:00Z", end="00:10"):
        return {"id": i, "repo": "o/r", "workflow_name": "CI", "name": name, "labels": [label],
                "runner_name": "x", "conclusion": "success", "created_at": created,
                "started_at": created, "completed_at": f"2026-01-01T{end}:00Z"}
    f, d = analyze([job(1, "fleet-a", end="00:30"),
                    job(2, "depot-u", "t (2)", "2026-01-01T00:05:00Z", "00:15"),  # overflow
                    job(3, "depot-u", "pinned"),
                    job(4, "depot-u-arm-4")], "2026-01-01", "2026-01-02")
    assert [j["id"] for j in f] == [1] and [j["id"] for j in d] == [2], (f, d)
    assert d[0]["load"] == 1 and d[0]["min"] == 10, d
    print("ok")


if __name__ == "__main__":
    args = sys.argv[1:]
    if args[:1] == ["fetch"] and len(args) == 5:
        fetch(*args[1:])
    elif args[:1] == ["report"] and len(args) == 4:
        with open(args[1]) as fh:
            report([json.loads(line) for line in fh], *args[2:])
    elif args == ["self-test"]:
        self_test()
    else:
        sys.exit(__doc__)
