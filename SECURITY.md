# Security policy

Please do not open a public issue for a vulnerability.

Report it through [GitHub's private form](https://github.com/guillermodoghel/clobber/security/advisories/new)
or write to security@clobberhq.com. Include the version or commit, the steps to reproduce it and
what an attacker could do with it.

Fixes land on `main`, which is the version we support.

The credentials in `compose.yaml` are public defaults for local use. A deployment that still uses
them is a configuration problem, not a vulnerability in Clobber.
