---
type: reference
---

# Minimal tools

`read`, `ls`, `glob` and `bash` provide code access. Use `write` for audit artifacts
inside the workspace; use bash with quoted absolute paths for an external report
directory. `glob` supports single-directory patterns such as `src/*.go`; use
`rg --files -g '*.go'` for recursive discovery instead of a `**` glob.
Always quote paths. Shell syntax depends on the runtime environment; on Windows
Git Bash is preferred. Consult each CLI's `--help` before unfamiliar options.

## Text and navigation

```sh
rg --files --hidden -g '!.git/**' -g '!.cyber/**'
rg --json --hidden -g '!.git/**' -g '!.cyber/**' -g '*.go' 'Authorize|CommandContext' .
rg -n -F 'FunctionName' src
```

When a report directory is assigned, its exclusions are also set in
RIPGREP_CONFIG_PATH. Honor the search exclusions shown in the system prompt.
`--no-config` bypasses
these defaults. rg exit 0 means matches, 1 means none, 2 means an error. Limit
large searches by path/language, then read surrounding code with line numbers.
This works on text in any language, without claiming semantic references.

## Structural filtering

```sh
ast-grep run --lang ts --pattern 'console.log($$$ARGS)' --json --globs '!.cyber/**' src
ast-grep run --lang go --pattern 'exec.Command($CMD, $$$ARGS)' --json --globs '!.cyber/**' .
```

Add the assigned report exclusion with `--globs` when it is inside
the repository. Supported parsers vary by language. JSON coordinates are zero
based; convert to one based lines in reports. A parse failure is not a zero-match
result. Simplify an ambiguous pattern and validate it on a small positive example.
Some patterns are arity-sensitive: `exec.Command($CMD, $$$ARGS)` matches calls
with arguments after the command; separately inspect single-argument calls.
Fall back to rg/read for unsupported syntax or languages. ast-grep supplies AST
patterns, not whole-program data flow or call graphs. Search exit 1 means no match;
other nonzero results need diagnosis and must remain visible in coverage.

## Dependency evidence

```sh
# Directory discovery (choose a scoped directory):
osv-scanner scan source --recursive --format json --no-call-analysis=go --no-call-analysis=rust --output-file <output>/osv.json .
# Explicit lockfile (do not append the directory from the previous example):
osv-scanner scan source --lockfile <path> --format json --no-call-analysis=go --no-call-analysis=rust --output-file <output>/osv.json
```

For directory scans add `--experimental-exclude .cyber` and exclude an assigned
report directory. Disable call analysis as shown to avoid build-script execution.
Prefer explicit discovered lockfiles/manifests when the repository contains
generated output or fixtures. `--help` lists supported inputs/options.
These are alternative recipes. Directory discovery honors .gitignore, including
an enclosing repository's rules for imported snapshots. Combining a lockfile
with an ignored directory can produce exit 127 / "could not determine extractor"
even when that lockfile works on its own. Retry the explicit lockfile recipe
without a positional directory. When ignored files are intentionally in scope,
use `--no-ignore` with that scoped directory and retain report exclusions; do not
expand the scan to the parent repository. Preserve the failed invocation too.
Version 2: exit 0 means a completed scan with no vulnerabilities; exit 1 means
vulnerabilities were found; exit 128 means no supported packages were found.
Other nonzero statuses are failures. Capture stderr and exit status even when
JSON exists. Do not auto-run dependency installers or remote build scripts.
Network/database failure means SCA incomplete. Cross-check ecosystem support,
multiple lockfiles, dev dependencies and actual reachable vulnerable code.

## Content leak evidence

```sh
proton -i . -c keys -j --no-stats -o <output>/proton.jsonl
proton --template-list -c keys
```

Read [proton documentation](cyber://proton/proton.md). Results aggregate by rule
and path; inspect all events to preserve multiple occurrences. The assigned
report directory and .git are excluded when applicable. No full Git-history scan or Gitleaks
parity is implied. Redact secret values in written findings and verify context.

## Optional source-audit tools (Arsenal)

`arsenal search audit` lists optional single-binary source-audit tools
supported on the current host (pass `--all` to inspect other platforms). They
are not required at startup; install only what matches the repository:

- `scc`: repository language, LOC and complexity profile
- `jq`: filter large JSON/JSONL tool outputs cleanly
- `gitleaks`: Git history secret scanning beyond `proton` current-tree checks
- `trivy`: offline IaC/Dockerfile/Kubernetes/Terraform misconfigurations
- `zizmor`: GitHub Actions CI supply-chain checks
- `opengrep`: optional pattern/taint rule helper (Linux/macOS)

```sh
scc --format json --exclude-dir .git,.cyber . > <output>/scc.json
gitleaks git --report-format json --report-path <output>/gitleaks.json .
trivy config --skip-check-update --skip-version-check --format json --output <output>/trivy.json .
zizmor --offline --format json .github/workflows > <output>/zizmor.json
```

## Binary inspection

`arsenal search reverse` lists only reverse tools supported on the current host.
Install only what matches the target format; do not install overlapping tools
unless the primary one cannot handle the target:

- Native decompilation & xrefs: prefer `zword` (pass `--store <output>/zword`
  after the subcommand so its cache stays out of the target repo); use `radare2`
  or `rizin` for low-level disassembly when needed.
- Capabilities, strings, rules & mitigations: `capa`, `floss`, `yara-x`
  (installed from upstream `yr`, invoked as `yara-x`), `checksec`.
- Android APK/DEX (zero-JVM): `ddc` (decompilation & progressive queries) or
  `apkscope` (security recon, URL/secret search & APK diff).
- Specialized formats: `wasm-tools` (WebAssembly), `goresym` / `redress` (Go
  binaries; check `redress` AGPL-3.0 license), `upx` (UPX unpacking), `7zz`.

After installation, verify the command and preserve its version output in the
evidence. These tools are optional and are not part of the required-tool preflight.

Use only tools confirmed available on this host (installed via `arsenal`,
present in `Tool versions`, or mounted via `--mcp-config`). Invoke executable
names directly:

```sh
zword find-function sample.bin main --store <output>/zword
zword callers sample.bin main --store <output>/zword
zword decompile sample.bin main --text --store <output>/zword > <output>/main.c
radare2 -N -q -c ij sample.exe > <output>/binary-info.json
radare2 -N -q -c 'aaa;aflj' sample.exe > <output>/functions.json
radare2 -N -q -c 'aaa;s entry0;pdfj' sample.exe > <output>/entry-disassembly.json
capa -q -j sample.exe > <output>/capa.json
floss -q -j sample.exe > <output>/floss.json
ddc --help                    # progressive manifest/string/xref/decompile queries on APK/DEX
apkscope --help               # APK security overview, URL/secret search and decompilation
yara-x scan --output-format json rules.yar sample.bin > <output>/yara.json
checksec file sample.bin --output json > <output>/checksec.json
wasm-tools print module.wasm > <output>/module.wat
```

When `--mcp-config` mounts external reverse-engineering MCP servers (such as
IDA Pro MCP, GhidraMCP, Binary Ninja MCP, REA or JADX MCP), each server alias
appears in Commands available through bash: discover its tools with
`<alias> --list` and `<alias> <tool> --help`.

Capture stderr and exit status too. radare2 uses `-v` for its version; `-N`
disables user startup scripts. capa includes its rules; matches describe
capabilities, not confirmed vulnerabilities. FLOSS decoding coverage depends on
target format/architecture; static strings alone do not establish code behavior.
Preserve incomplete-analysis warnings. Do not execute samples unless the task
explicitly authorizes it. Record file hashes, addresses/offsets, relevant
instructions and unresolved analysis. Record unsupported formats or missing
host tools explicitly in coverage.

## Git and tools

Git is supplied by the environment. Use `git status`, `git diff`, `git show` and
`git log` for repository context when available; report the limit if it is absent.
Do not print credential-bearing remote URLs. Tool versions appear in the system
prompt and, for local report runs, in run.json.
`arsenal add owner/repo --name NAME --pattern PATTERN` retains third-party GitHub
release support; this is not a general go/npm/pip/source build installer.
