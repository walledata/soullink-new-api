"""Local sync controls for New API. Runs with no network, shell privileges or gateway credentials."""

import http.client, http.server, json, os, re, socket, socketserver
import subprocess, threading, time
from pathlib import Path

ORIGIN = os.environ["VERSE_ORIGIN"]
BASE = "/_verse/channel-sync"
JOBS = {BASE + "/1": "openrouter-newapi-sync", BASE + "/2": "cerebras-newapi-prices"}
LOCK = threading.Lock()
BACKEND = "/run/verse-caddy/newapi.sock"
EXTRA = (
    "ActiveState",
    "ExecMainStartTimestampMonotonic",
    "ExecMainExitTimestampMonotonic",
    "ExecMainStatus",
    "Result",
)


class Internal(http.client.HTTPConnection):
    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.settimeout(6)
        self.sock.connect(BACKEND)


def upstream(path, headers=None, cap=262144):
    conn = Internal("localhost")
    try:
        conn.request("GET", path, headers=headers or {})
        res = conn.getresponse()
        body = res.read(cap + 1)
        if res.status != 200 or len(body) > cap:
            raise ValueError("unexpected response")
        return body, res.getheader("Content-Type", "")
    finally:
        conn.close()


def single(headers, name, default=None):
    values = headers.get_all(name, [])
    if len(values) > 1:
        raise ValueError("ambiguous header")
    return values[0] if values else default


def actor(headers):
    if (
        single(headers, "Origin") != ORIGIN
        or single(headers, "Sec-Fetch-Site", "same-origin") != "same-origin"
        or single(headers, "X-Verse-Sync") != "1"
        or single(headers, "Content-Length", "0") != "0"
        or single(headers, "Transfer-Encoding") is not None
        or single(headers, "Expect") is not None
    ):
        return None
    media = single(headers, "Content-Type", "")
    if not re.fullmatch(r'application/json(?:\s*;\s*charset=(?:utf-8|"utf-8"))?', media, re.I):
        return None
    bearer = single(headers, "Authorization", "")
    if not re.fullmatch(r"Bearer [a-zA-Z0-9._~+/-]+=*", bearer):
        return None
    for path in ("/api/user/sessions", "/api/user/self"):
        raw, typ = upstream(path, {"Authorization": bearer})
        if typ.split(";")[0].strip().lower() != "application/json":
            return None
        result = json.loads(raw)
        if result.get("success") is not True:
            return None
    user = result.get("data") or {}
    perms = ((user.get("permissions") or {}).get("admin_permissions") or {}).get("channel") or {}
    uid = user.get("id")
    if (
        type(uid) is int
        and uid > 0
        and user.get("role") in (10, 100)
        and type(user.get("status")) is int
        and user["status"] == 1
        and all(perms.get(k) is True for k in ("read", "operate", "write"))
    ):
        return uid
    return None


def show(unit, keys=EXTRA):
    raw = subprocess.check_output(
        ["/usr/bin/systemctl", "show", unit, "--property=" + ",".join(keys)],
        timeout=4,
        text=True,
        stderr=subprocess.DEVNULL,
    )
    d = dict(line.split("=", 1) for line in raw.splitlines() if "=" in line)
    if not all(k in d for k in keys):
        raise RuntimeError("incomplete service state")
    return d


def start(job):
    # Only these fixed watches may activate the existing units. No service name comes from the client.
    for name in JOBS.values():
        prior = show(name + ".service")
        if prior["ActiveState"] not in ("inactive", "failed"):
            return 409, "已有同步任务运行中，请稍后查看结果。"
        if name == job:
            old = prior["ExecMainStartTimestampMonotonic"]
            last = int(prior["ExecMainExitTimestampMonotonic"]) / 1e6
            if last and time.monotonic() - last < 15:
                return 429, "刚完成同步，请稍后再试。"
        # A manual start must not run into an imminent timer for either job.
        timer = show(name + ".timer", ("ActiveState", "NextElapseUSecRealtime"))
        if timer["ActiveState"] != "active":
            return 503, "定时任务未就绪，请检查服务。"
        due = timer["NextElapseUSecRealtime"].rsplit(" ", 1)[0]
        upcoming = time.mktime(time.strptime(due, "%a %Y-%m-%d %H:%M:%S")) - time.time()
        if upcoming <= 190:
            return 409, "自动同步即将开始，请稍后查看结果。"
    if any(
        show("verse-ui-" + unit + ".path", ("SubState",))["SubState"] != "waiting"
        for unit in JOBS.values()
    ):
        return 503, "同步入口暂未就绪。"
    p = Path("/run/verse-ui") / (job + ".request")
    with p.open("w") as f:
        f.write(str(time.monotonic_ns()))
    sent = time.monotonic()
    while time.monotonic() - sent < 190:
        time.sleep(0.45)
        cur = show(job + ".service")
        if cur["ExecMainStartTimestampMonotonic"] == old:
            if time.monotonic() - sent > 6:
                break
            continue
        if cur["ActiveState"] in ("activating", "active", "deactivating", "reloading"):
            continue
        if (
            cur["ActiveState"] == "inactive"
            and cur["Result"] == "success"
            and cur["ExecMainStatus"] == "0"
        ):
            return 200, "模型和价格已同步"
        if cur["Result"] == "timeout":
            return 504, "同步超时，请先核对原任务。"
        return 502, "同步任务失败，请查看服务器任务记录。"
    return 504, "暂时无法确认同步结果，请查看任务记录后再试。"


class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def setup(self):
        super().setup()
        self.connection.settimeout(10)

    def emit(self, n, body, typ):
        self.send_response(n)
        self.send_header("Content-Type", typ)
        self.send_header("Cache-Control", "no-store")
        self.send_header("X-Content-Type-Options", "nosniff")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Connection", "close")
        self.end_headers()
        self.wfile.write(body)

    def result(self, n, msg):
        self.emit(
            n,
            json.dumps(dict(success=n == 200, message=msg), ensure_ascii=False).encode(),
            "application/json; charset=utf-8",
        )

    def do_GET(self):
        self.result(405, "POST required")

    def do_POST(self):
        if self.path not in JOBS:
            return self.result(404, "Unknown channel")
        try:
            uid = actor(self.headers)
        except Exception:
            uid = None
        if not uid:
            return self.result(403, "Access denied")
        if not LOCK.acquire(blocking=False):
            return self.result(409, "已有同步任务运行中。")
        job = JOBS[self.path]
        try:
            try:
                status, message = start(job)
            except Exception as exc:
                print("sync check failed", job, type(exc).__name__, flush=True)
                status, message = 503, "无法确认后台任务状态，请稍后重试。"
            print("manual sync", job, "admin", uid, "status", status, flush=True)
        finally:
            LOCK.release()
        self.result(status, message)


class Server(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    daemon_threads = True

    def handle_error(self, *args):
        pass


if __name__ == "__main__":
    assert os.environ.get("LISTEN_FDS") == "1" and os.environ.get("LISTEN_PID") == str(os.getpid())
    server = Server("local", Handler, bind_and_activate=False)
    server.socket.close()
    server.socket = socket.socket(fileno=3)
    server.serve_forever()
