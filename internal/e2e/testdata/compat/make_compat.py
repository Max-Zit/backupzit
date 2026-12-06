"""Builds small repositories with the agent CLI of old release tags.

Usage: python make_compat.py <scratch> <out> <tag> [<tag> ...]
 - <scratch>/bin-<tag>.exe is the agent CLI built from the tag
 - <out>/<tag>/{plain,enc}/ gets the repositories, <out>/<tag>/expected.json
   the SHA-256 of every file of both backups (snapshot 1 and snapshot 2)
Only synthetic data. The password is a throw-away test value.
"""
import hashlib, json, os, random, shutil, subprocess, sys

scratch, out, tags = sys.argv[1], sys.argv[2], sys.argv[3:]
PASSWORD = "compat-test-password"


def make_tree(root, version):
    rng = random.Random(1234)  # the same bytes for every tag
    files = {}

    def put(rel, data):
        p = os.path.join(root, *rel.split("/"))
        os.makedirs(os.path.dirname(p), exist_ok=True)
        with open(p, "wb") as f:
            f.write(data)
        files[rel] = data

    put("readme.txt", b"BackupZit compatibility fixture\n" * 40)
    put("empty.bin", b"")
    put("random/a.bin", bytes(rng.getrandbits(8) for _ in range(20000)))
    put("random/b.bin", bytes(rng.getrandbits(8) for _ in range(5000)))
    put("text/lorem.txt", (b"lorem ipsum dolor sit amet " * 900))
    put("unicode/ünï/ćčž.txt", "käse ✓\n".encode() * 50)
    put("deep/a/b/c/d/e/leaf.txt", b"leaf\n")
    # a file whose content repeats, so that deduplication has something to do
    put("dup/one.bin", b"D" * 70000)
    put("dup/two.bin", b"D" * 70000)
    if version == 2:  # the second backup: one file changed, one added, one removed
        put("text/lorem.txt", (b"lorem ipsum dolor sit amet " * 900) + b"changed in snapshot 2\n")
        put("added/new.txt", b"new in snapshot 2\n" * 100)
        os.remove(os.path.join(root, "dup", "two.bin"))
        del files["dup/two.bin"]
    return {k: {"sha256": hashlib.sha256(v).hexdigest(), "size": len(v)} for k, v in files.items()}


def run(exe, *args, env=None):
    e = dict(os.environ)
    e.update(env or {})
    r = subprocess.run([exe, *args], capture_output=True, text=True, env=e)
    if r.returncode != 0:
        raise SystemExit(f"{exe} {' '.join(args)} failed:\n{r.stdout}\n{r.stderr}")
    return r.stdout


for tag in tags:
    exe = os.path.join(scratch, f"bin-{tag}.exe")
    dest = os.path.join(out, tag)
    shutil.rmtree(dest, ignore_errors=True)
    os.makedirs(dest)
    src = os.path.join(scratch, "src-" + tag)
    expected = {}
    for kind, env in (("plain", {}), ("enc", {"BACKUPZIT_PASSWORD": PASSWORD})):
        env = dict(env)
        env.pop("BACKUPZIT_PASSWORD", None) if kind == "plain" else None
        repo = os.path.join(dest, kind)
        os.makedirs(repo)
        run(exe, "init", "--repo", repo, env=env)
        shutil.rmtree(src, ignore_errors=True)
        os.makedirs(src)
        expected["1"] = make_tree(src, 1)
        run(exe, "backup", "--repo", repo, "--host", "compat", src, env=env)
        shutil.rmtree(src)
        os.makedirs(src)
        expected["2"] = make_tree(src, 2)
        run(exe, "backup", "--repo", repo, "--host", "compat", src, env=env)
        shutil.rmtree(src)
    with open(os.path.join(dest, "expected.json"), "w") as f:
        json.dump({"tag": tag, "password": PASSWORD, "snapshots": expected}, f, indent=1, sort_keys=True)
    print(tag, "ok")
