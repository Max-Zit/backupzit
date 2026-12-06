# Compatibility repositories

Small repositories (plain and encrypted, two backups each) written by the
agent CLI of released versions. `internal/e2e/compat_test.go` opens them with
the current code, runs a full data check, restores both backups and compares
SHA-256 sums with `expected.json`, then takes a new backup on top.
`tamper_test.go` flips single bits in the copies and checks that nothing is
ever restored silently wrong.

The files are binary: `.gitattributes` marks the folder `-text`.

## Adding a version

```sh
git archive <tag> | tar -x -C /tmp/src-<tag>
(cd /tmp/src-<tag> && go build -o /tmp/bin-<tag>.exe ./cmd/backupzit-agent)
python make_compat.py /tmp <this folder> <tag>
```

(`make_compat.py` expects `bin-<tag>.exe` in the first folder; the extension
is only a naming convention of the script.) The data is synthetic; the
password in `expected.json` is a throw-away test value. Never replace a
fixture with a repository of the same version made by another build: the
point is that the bytes were written by that release.
