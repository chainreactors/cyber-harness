---
type: Tool Playbook
title: spray
description: Use this playbook when working with spray for web probing, HTTP fingerprints, exposed paths, and application analysis.
tags: [easm, web]
status: stable
generated: { by: process:okf-maintain, at: 2026-08-02T11:46:25Z }
---

# Spray

Spray is the web probing and HTTP fingerprint tool in cyber.

Capabilities:

- probe URLs and HTTP services discovered from targets or service scan output
- collect status code, title, content length, redirects, headers, and response metadata
- match web fingerprints, components, CMS, frameworks, and focus technologies
- discover common files, interesting paths, crawl output, and exposed resources
- report errors, timeouts, blocked responses, and missing evidence

Common usage:

```bash
spray -u <url> --finger
spray -l <url-file> --finger --common -f results.jsonl
spray -u <url> -D -f paths.jsonl
spray -u <url> -d wordlist.txt --filter 'current.Status != 404' -j
```

Key flags:

- `-u <url>`: target URL (repeatable).
- `-l <file>`: URL list file (one URL per line; accepts `-` for stdin).
- `-D` / `--default`: enable path brute-forcing using the built-in default dictionary.
- `-d <file>` / `--dict <file>`: custom wordlist file for path discovery (repeatable).
- `--finger`, `--active`, `--common`, `--crawl`: enable fingerprint matching, active finger probes, common files, and crawling.
- `-f <file>` / `--file <file>`: write results to a file. The default file format (`-O json`) writes **JSON Lines** (one JSON object per line, not a JSON array) — name the file `.jsonl` and parse it line by line (`json.loads` per line, not `json.load`).
- `-O <format>` / `--file-output <format>`: file output format (`json` for JSON Lines [default], `csv`, `full`, or comma-separated probe fields).
- `-o <mode>` / `--probe <mode>`: console output mode (`tree`, `full`, or comma-separated fields) — **not** an output filename (use `-f` to save to a file).
- `-j` / `--json`: emit JSON Lines on stdout.
- `--filter <expr>` / `--match <expr>`: custom response filter or match expression (e.g. `--filter 'current.Body contains "not found"'`).
- `-t <n>` / `--thread <n>`, `-T <sec>` / `--timeout <sec>`: concurrency per pool (default 20) and per-request timeout in seconds (default 5).

Notes:

- Use spray when the task is about web identity, exposed resources, or HTTP evidence.
- Only one spray scan executes at a time within a runner instance; avoid firing many concurrent background brute scans against the same host.
- Fingerprints and paths describe observed web behavior; user intent decides whether to summarize, analyze, review, or plan follow-up checks.

## Related concepts

- Spray probes web services discovered by [gogo](gogo.md), [passive](cyber://skills/passive/passive.md),
  or the [scan pipeline](scan.md).
- Use [katana](katana.md) for deeper parameter-aware crawling and
  [playwright](cyber:/skills/runtime/playwright.md) for rendered, interactive application behavior.
- Resolve fingerprints with [cyberhub](cyber:/skills/runtime/search.md), execute matching
  POCs with [neutron](neutron.md), and inspect exposed text with
  [proton](proton.md).
