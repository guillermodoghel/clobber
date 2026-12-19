# Contributing to Clobber

Thanks for helping. Bug reports, docs fixes, examples and code are all welcome.

## Before you start

- For a small fix, open a pull request directly.
- For a new feature or a change to the engine, open an issue first so we can agree on the approach
  before you spend time on it.
- For questions, use [Discord](https://discord.gg/sX4grAexKM).

## Set up

You need Go 1.25 or later. Docker is only needed for the local stack (see the
[README](README.md)), and Node 22 for `dashboard/` and `ui/`.

```bash
git clone https://github.com/guillermodoghel/clobber.git
cd clobber
make test
```

Tests that need Postgres skip themselves unless `CLOBBER_TEST_PG` is set.

## Rules the code has to keep

- **The engine stays deterministic.** No IO, clock reads, randomness or floats in `engine/`. Time
  arrives as a field on the command.
- **The ledger stays balanced.** Integer arithmetic only, and every command conserves value.
- **Money is a decimal string** at the API boundary, never a float.
- **Tenants stay isolated.** A request from one tenant must not be able to reach another's data.
- **Errors come from `errors/`.** Use the codes in the catalog instead of inventing one in place.
- **No em dash characters** in code, comments or docs. `make check-emdash` looks for them.

## Open a pull request

1. Add a test with the change. A bug fix needs a test that fails without it.
2. Run `make check`. If you touched matching, also run `make difftest-naive`.
3. Use a [conventional commit](https://www.conventionalcommits.org) title, such as
   `fix(gateway): ...`.
4. Say what changed, why, and how you tested it.

By contributing you agree that your work is licensed under the [Apache License 2.0](LICENSE).
