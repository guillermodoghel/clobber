#!/usr/bin/env bash
# The env registry gate: every environment variable name the source actually references must
# have an entry in deploy/env/manifest.toml. Names and services only, never values.
#
# Sources checked here are the ones a plain grep can find deterministically in CI: os.Getenv (and
# the getenv/envOr/envInt/envDuration/envBool indirection soladad's flag parsing uses) in Go, and
# process.env.NAME in the dashboard/site/ui/controlplane TypeScript. Four more sources named in
# CLO-44 (deploy/sandbox/*.env.example, dashboard/.env.example, `gh secret list`, `vercel env ls`,
# ~/.config/clobber/*.env) feed the manifest by hand instead: they are either not code references
# at all (a systemd EnvironmentFile substituted into a CLI flag, a GitHub Actions secret, a
# workstation dotfile) or need network/auth this script does not assume. A manifest entry with no
# corresponding code hit is fine; a code hit with no manifest entry is not, and that is the only
# thing this script polices. -E throughout, deliberately: no -P, so this runs the same on the BSD
# grep macOS ships and the GNU grep CI runs (see scripts/check-emdash.py for the same lesson
# learned the hard way).
#
# Usage: scripts/env-names.sh [-v]
#   -v   print every manifest entry as "NAME service" instead of just the pass/fail line.

set -euo pipefail
cd "$(dirname "$0")/.."

MANIFEST=deploy/env/manifest.toml

# Dependencies are not our source: without these excludes the TS grep drowns in next-auth's
# provider env names and vite's debug knobs the moment dashboard/node_modules exists, so the
# gate only held on a checkout that had never run npm install.
EXCLUDES='--exclude-dir=node_modules --exclude-dir=.next --exclude-dir=dist'

names_in_code() {
    {
        grep -rhn $EXCLUDES --include='*.go' -oE '[Gg]etenv\("[A-Z0-9_]+"\)' . 2>/dev/null \
            | grep -oE '"[A-Z0-9_]+"'
        grep -rhn $EXCLUDES --include='*.go' -oE '(envOr|envInt(64)?|envDuration|envBool)\(getenv, *"[A-Z0-9_]+"' . 2>/dev/null \
            | grep -oE '"[A-Z0-9_]+"'
        grep -rhn $EXCLUDES --include='*.go' -oE '\b[A-Za-z]+Env *= *"[A-Z0-9_]+"' . 2>/dev/null \
            | grep -oE '"[A-Z0-9_]+"'
        grep -rIhn $EXCLUDES --include='*.ts' --include='*.tsx' --include='*.mjs' -oE 'process\.env\.[A-Z0-9_]+' \
            dashboard site ui controlplane 2>/dev/null \
            | sed -E 's/^.*process\.env\.//'
    } | tr -d '"' | grep -vx 'NAME' | sort -u
}

names_in_manifest() {
    grep -oE '^name *= *"[A-Z0-9_]+"' "$MANIFEST" | grep -oE '"[A-Z0-9_]+"' | tr -d '"' | sort -u
}

if [ "${1:-}" = "-v" ]; then
    awk '
        /^\[\[var\]\]/ { name = ""; service = "" }
        /^name *=/     { name = $0; sub(/^name *= *"/, "", name); sub(/".*/, "", name) }
        /^service *=/  { service = $0; sub(/^service *= *"/, "", service); sub(/".*/, "", service)
                         print name, service }
    ' "$MANIFEST"
fi

missing=$(comm -23 <(names_in_code) <(names_in_manifest))
if [ -n "$missing" ]; then
    echo "env-names: referenced in code but missing from $MANIFEST:" >&2
    echo "$missing" >&2
    exit 1
fi

total=$(names_in_manifest | wc -l | tr -d ' ')
code=$(names_in_code | wc -l | tr -d ' ')
echo "env-names: ok, $code code-referenced names covered, $total total in manifest"
