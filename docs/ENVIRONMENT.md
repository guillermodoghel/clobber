# ENVIRONMENT.md: the env variable registry

`deploy/env/manifest.toml` is the source of truth for every environment variable name the system
reads: which service owns it, which tier it belongs on, whether it is required, whether it is
ever readable back, and one line on what it means. It carries **names and meaning only, never
values**. This file explains the model the manifest encodes, points at the files that used to
carry that documentation on their own, and says how to add a variable.

See docs/MAP.md for where this fits, and CLO-44 (project "Env store: Vercel as the source of
truth") for why the manifest exists at all: nothing else in that project can be checked until the
registry does.

## The model

One Vercel project per service, one variable per row in the manifest:

- `service` is one of: `dashboard`, `common`, `clobberd`, `clobber-cp`, `clobber-router`,
  `clobberlogs`, `clobbersim`, `soladad`, `ci`, `workstation`. The Vercel project for a service is
  `clobber-env-<service>` (`clobber-env-clobberd`, `clobber-env-dashboard`, and so on). A variable
  read by more than one service (the New Relic license key, read by both `clobberd` and
  `clobberlogs`) files under `common` instead of picking one owner arbitrarily.
- `tiers` are Vercel's own environment tiers: `production`, `preview`, `development`. `ci` and
  `workstation` are not Vercel tiers; a variable filed there lives in a GitHub Actions secret or a
  workstation dotfile instead, and the manifest says so in its `consumer` field.
- `required` is `false` by default for anything gated on `ci` or `workstation`: test-only and
  benchmark-only knobs (`CLOBBER_SOAK`, `CLOBBER_PERF`, `CLOBBERLOAD_KEYS`, ...) should not make
  `scripts/env-names.sh` scream about a laptop that never runs the soak.
- `readable = false` is the exception, not the default, and always carries its reason in `doc`:
  a bearer token or a signing key has no legitimate reason to be read back once set, so its Vercel
  entry should be write-only ("Sensitive" in the Vercel UI, added interactively, never a value in
  a session command), generalizing the same rule the dashboard's own secrets already follow.

## Merge order

A process reads `common` first, then its own service's variables layered on top; a name present
in both wins on the service-specific side. This mirrors how the systemd `EnvironmentFile` and
Vercel's own project-then-environment layering already work: nothing new to build, just a naming
convention the manifest now writes down in one place instead of scattered across service env
files.

## Where the doc used to live, and still partly does

- `deploy/sandbox/*.env.example` remains what an operator copies when bootstrapping a box by
  hand (see `deploy/sandbox/README.md`); each file now opens with a one-line pointer back here
  instead of carrying its own explanation as the only copy of it.
- `dashboard/.env.example` is the same story for the dashboard's local dev setup.
- Two of the manifest's sources are not files at all and are not mechanically checked:
  `gh secret list -R clobberhq/clobber` (the `ci` service's GitHub Actions secrets) and
  `~/.config/clobber/*.env` (workstation-only credentials, one file per tool, never in the repo).
  Their names are folded into the manifest by hand; `scripts/env-names.sh` does not and cannot
  re-derive them, since both need auth this repo does not assume a CI runner or a fresh checkout
  has.

## How to add a variable

1. Add a `[[var]]` block to `deploy/env/manifest.toml`: `name`, `service`, `tiers`, `required`,
   `readable`, `consumer` (the file and function, or the deploy mechanism, that reads it), `doc`
   (one line, meaning only).
2. Run `make env-names` (`scripts/env-names.sh`). It fails if the variable is already referenced
   in Go (`os.Getenv`, or the `getenv`/`envOr`/`envInt`/`envInt64`/`envDuration`/`envBool`
   indirection `solada/cmd/soladad` parses its flags through) or in dashboard/site/ui/controlplane
   TypeScript (`process.env.NAME`) but still missing from the manifest; run `-v` to list every
   manifest entry as `NAME service`.
3. If the variable is a real secret value, set it in the matching `clobber-env-<service>` Vercel
   project (Sensitive if `readable = false`), not in this repo, not in a session command.
4. If it changes behavior in a way future sessions need to know about, add a line to
   `docs/DECISIONS.md` and regenerate the index (`make decisions-index`) in the same commit.

## Known gap: `soladad`'s manifest coverage came from a wider source than the mechanical check

`scripts/env-names.sh` mechanically re-derives most of `deploy/env/manifest.toml`'s Go-side
entries straight from `os.Getenv` calls, plus `solada/cmd/soladad`'s `getenv`/`envOr`/`envInt`-
family indirection and a generic `xxxEnv = "NAME"` local-constant pattern (`difftest/crash_test.go`
and `difftest/oracle_test.go` use exactly that shape). Four names, all confirmed by reading the
code directly rather than by any pattern the script runs, are filed in the manifest but are not
and cannot be mechanically re-derived: `CLOBBER_ROUTER_CP_TOKEN` and `CLOBBER_ROUTER_CP_PUBKEY`
(the `clobber-router` binary takes both only as CLI flags; the systemd `EnvironmentFile`
substitutes them in, so there is no `os.Getenv` call to find), and the three `ci`-only GitHub
Actions secrets named directly in `CLAUDE.md`'s issue text (`CLOUDFLARE_API_TOKEN`,
`VERCEL_TOKEN`, `DD_TOKEN`). A future change to any of those four will not be caught by
`make env-names`; treat the deploy/sandbox `.service` files and `.github/workflows/*.yml` as their
source of truth until a card gives the script a reason to parse those too.
