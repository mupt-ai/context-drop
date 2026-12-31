#!/usr/bin/python3 -I
"""Root entry point for one dedicated VM. JSON arrives only over stdin."""
import base64
import fcntl
import hashlib
import json
import os
from pathlib import Path
import pwd
import re
import resource
import subprocess
import sys
import tempfile
import time
import uuid

RUN = Path("/run/cdrop")
HOME = RUN / "home"
WORK = Path("/workspace")
ENV = dict(CDROP_PI_DECISIONS="1", HOME=str(HOME), PATH="/usr/local/bin:/usr/bin:/bin", LANG="C.UTF-8",
           PI_CODING_AGENT_SESSION_DIR=str(WORK / ".sessions"), GIT_TERMINAL_PROMPT="0")


def require(condition):
    if not condition:
        raise ValueError("invalid guest input")


def model_auth(c):
    auth = {}
    if "codex" in c:
        codex = c["codex"]
        if codex.get("OPENAI_API_KEY"):
            auth["openai"] = dict(type="api_key", key=codex["OPENAI_API_KEY"])
        else:
            tokens = codex["tokens"]
            access = tokens["access_token"]
            claims = access.split(".")[1]
            expires = json.loads(base64.urlsafe_b64decode(claims + "==="))["exp"] * 1000
            auth["openai-codex"] = dict(type="oauth", access=access, expires=expires,
                                        refresh=tokens["refresh_token"], accountId=tokens["account_id"])
    for key, entry in c.get("opencode", {}).items():
        require(re.fullmatch(r"[a-z0-9-]+", key))
        if entry["type"] == "api":
            auth[key] = dict(type="api_key", key=entry["key"])
        elif key == "openai" and entry["type"] == "oauth":
            auth["openai-codex"] = {k: entry[k] for k in ("type", "access", "refresh", "expires", "accountId")}
        else:
            raise ValueError("unsupported provider")
    auth.update(c.get("pi", {}))
    return auth


def write(path, data):
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(dir=path.parent, mode="w", delete=False) as f:
        f.write(data if isinstance(data, str) else json.dumps(data))
    os.replace(f.name, path)


def configure(d, home):
    c = d["credentials"]
    auth = model_auth(c)
    agent = home / ".pi/agent"
    write(agent / "auth.json", auth)
    if d.get("model"):
        provider, sep, model = d["model"].partition("/")
        if not sep:
            provider, model = next(iter(auth)), provider
        require(provider in auth and model)
    else:
        provider = next(iter(auth))
        model = {"openai": "gpt-6.2-sol", "openai-codex": "gpt-6.2-sol", "opencode": "kimi-k3.1-pro",
                 "opencode-go": "kimi-k3.1-pro"}.get(provider)
    settings = dict(defaultProvider=provider)
    if model:
        settings["defaultModel"] = model
    write(agent / "settings.json", settings)
    for name, source in (d.get("extensions") or c.get("extensions") or {}).items():
        require(re.fullmatch(r"[a-zA-Z0-9_-]+\.(ts|js)", name) and not name.startswith("context-drop"))
        require(isinstance(source, str))
        write(agent / "extensions" / name, source)
    if "github" in c:
        require(d.get("repo") and re.fullmatch(r"[A-Za-z0-9_.-]+", c["github"]))
        write(home / ".config/gh/config.yml", 'version: "1"\n')
        write(home / ".config/gh/hosts.yml", "github.com:\n  user: x-access-token\n  git_protocol: https\n  oauth_token: " + c["github"] + "\n")
    else:
        (home / ".config/gh/hosts.yml").unlink(missing_ok=True)
    write(home / ".context-drop/org.json", dict(server=d["server"], org=d["org"],
                                                machine=d["machine"], credential=d["token"]))


def run(*args, **options):
    subprocess.run(args, check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                   stdin=subprocess.DEVNULL, env=ENV, **options)


def prepare(d, refresh):
    # No privileged writes through guest-controlled paths, including restored volume contents.
    os.chdir(HOME)
    if refresh:
        configure(d, HOME)
        return
    repo = WORK / "repo"
    (WORK / ".sessions").mkdir(exist_ok=True)
    configure(d, HOME)
    run("cdrop", "setup", "agents", "--agents", "pi", "--yes", "--mcp")
    if d["credentials"].get("github"):
        run("gh", "auth", "setup-git", "--hostname", "github.com")
    run("git", "config", "--global", "user.name", d["machine"])
    run("git", "config", "--global", "user.email", d["machine"] + "@users.noreply.github.com")
    if d.get("repo"):
        url = "https://github.com/" + d["repo"] + ".git"
        if not repo.exists():
            with tempfile.TemporaryDirectory(dir=WORK) as stage:
                checkout = Path(stage) / "checkout"
                run("git", "clone", "--", url, checkout)
                os.rename(checkout, repo)
        origin = subprocess.check_output(["git", "-C", repo, "remote", "get-url", "origin"], env=ENV)
        require(origin.decode().strip() == url)
    else:
        repo.mkdir(exist_ok=True)


def bootstrap(d):
    require(os.getuid() == 0 and WORK.is_dir() and not WORK.is_symlink())
    RUN.mkdir(mode=0o711, exist_ok=True)
    if subprocess.check_output(["findmnt", "-n", "-o", "FSTYPE", "-T", RUN]).strip() != b"tmpfs":
        run("mount", "-t", "tmpfs", "-o", "nodev,nosuid", "tmpfs", str(RUN))
    require(subprocess.check_output(["findmnt", "-n", "-o", "FSTYPE", "-T", RUN]).strip() == b"tmpfs")
    require(len(Path("/proc/swaps").read_text().splitlines()) == 1)
    require(str(uuid.UUID(d["session_id"])) == d["session_id"])
    require(re.fullmatch("cloud-[a-z0-9-]+", d["machine"]))
    require(d["org"] and d["token"] and d["server"].startswith("https://"))
    if d.get("repo"):
        require(re.fullmatch(r"[\w-]+/[\w-][\w.-]*", d["repo"], re.ASCII))
    RUN.chmod(0o711)
    lock = (RUN / "lock").open("w")
    fcntl.flock(lock, fcntl.LOCK_EX)
    user = pwd.getpwnam("pi")
    HOME.mkdir(exist_ok=True)
    os.chown(HOME, user.pw_uid, user.pw_gid)
    os.chown(WORK, user.pw_uid, user.pw_gid)
    stamp = RUN / "ready"
    identity = [d[k] for k in ("server", "org", "machine", "session_id")] + [d.get("repo")]
    refresh = stamp.exists()
    if refresh:
        require(json.loads(stamp.read_text()) == identity)
    subprocess.run([sys.executable, "-I", __file__, "refresh" if refresh else "prepare"],
                   user="pi", group="pi", extra_groups=[], env=ENV,
                   input=json.dumps(d).encode(), check=True,
                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    write(stamp, identity)
    # The server rotates the membership on re-bootstrap. tmux survives the daemon restart.
    # Use a dedicated tmux server so restarting the daemon leaves Pi alone.
    service = ["/usr/sbin/runuser", "-u", "pi", "--", "setpriv", "--no-new-privs",
               "tmux", "-L", "cdrop-daemon"]
    if refresh:
        subprocess.run([*service, "kill-server"], env=ENV, stderr=subprocess.DEVNULL)
    run(*service, "new-session", "-d", "-c", str(WORK / "repo"),
        "env", "-u", "TMUX", "-u", "TMUX_PANE", "cdrop", "daemon", "--allow-start", "mine")
    if d.get("resume"):
        run("/usr/sbin/runuser", "-u", "pi", "--", sys.executable, "-I", __file__, "resume", d["session_id"])


def resume(sid):
    os.chdir(WORK / "repo")
    # The initial RPC also starts in tmux. Repeated boots must never fork the same session.
    def live():
        for entry in (HOME / ".context-drop/pi").glob("*.json"):
            data = json.loads(entry.read_text())
            if data["sessionId"] == sid and Path(data["socket"]).is_socket() and Path("/proc", str(data["pid"])).exists():
                return True
        return False

    if not live():
        run("tmux", "new-session", "-d", "-s", "cloud", "pi", "--no-approve", "--session-id", sid)
        for _ in range(150):
            if live():
                break
            time.sleep(0.1)
        require(live())
    agent = "pi-" + hashlib.sha256(("pi:" + sid).encode()).hexdigest()[:8]
    run("cdrop", "share", agent)


if __name__ == "__main__":
    os.umask(0o077)
    resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
    try:
        if os.getuid() == 0:
            bootstrap(json.load(sys.stdin))
        elif sys.argv[1] in ("prepare", "refresh"):
            prepare(json.load(sys.stdin), sys.argv[1] == "refresh")
        elif sys.argv[1] == "resume":
            resume(sys.argv[2])
    except Exception:
        sys.exit("cloud guest bootstrap failed")
