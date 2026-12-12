# Contributing to BackupZit

Thank you for helping! BackupZit is free software under the GNU AGPLv3.

## Questions, bugs and ideas

- **Bugs:** open an [issue](https://github.com/Max-Zit/backupzit/issues) with the BackupZit version, the operating system of the console and the agent, what you did, what happened and what you expected. Logs help: *Agents → Get log* and *Settings → Diagnostics* in the console.
- **Ideas:** open an issue that describes the problem you want to solve.
- **Security problems:** do not open a public issue; see [SECURITY.md](SECURITY.md).

## Code

1. Go (the version in `go.mod`) is all you need: `go build ./cmd/...` and `go test ./...` (the tests start an embedded PostgreSQL).
2. Keep changes focused, with tests for new behavior.
3. Functional changes update the built-in user guide (`internal/server/templates/doc_*.html` and the translations in `internal/server/templates/docs/<lang>/`) and the UI texts in all 15 catalogs (`internal/server/i18n/`); `go run ./tools/i18n missing sr` lists missing texts.
4. New dependencies must have a license compatible with the AGPLv3; `go run ./tools/licenses > THIRD_PARTY_LICENSES.txt` checks it and updates the list (CI fails when the committed file differs from its output).

## Contributor License Agreement

Before we can merge a pull request, every author of its commits signs the
[Max-Zit Contributor License Agreement](https://github.com/Max-Zit/backupzit/blob/main/CLA.md) once. It covers all
Max-Zit repositories and all your past and future contributions to them.

In short: you keep the copyright in your work and can use it for anything else; you give the maintainer the right to
use and distribute your contribution under any license (today the project is AGPLv3), so the project can stay in one
hand and does not need everyone's permission for later decisions. Contributions that are included are credited in the
release notes.

To sign, comment on your pull request with exactly:

> I have read the Max-Zit CLA 1.0 and I agree to it for all my contributions to Max-Zit projects.

The **CLA** check on the pull request turns green when all authors have signed. Bug reports, ideas and test results
in issues and discussions need no CLA.
