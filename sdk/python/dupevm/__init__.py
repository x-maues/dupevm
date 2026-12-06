"""Python client for dupevm: create, run, snapshot and fork microVMs.

    from dupevm import Client

    vm = Client().create()
    print(vm.sh("uname -a").stdout)
    for child in vm.fork(3):
        child.sh("echo hi from $(hostname)")

No dependencies beyond the standard library.
"""

from __future__ import annotations

import json
import os
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass

__all__ = ["Client", "VM", "Snapshot", "ExecResult", "DupeError"]

DEFAULT_URL = "http://127.0.0.1:7070"


class DupeError(Exception):
    def __init__(self, status: int, message: str):
        super().__init__(f"{status}: {message}")
        self.status = status
        self.message = message


@dataclass
class ExecResult:
    exit_code: int
    stdout: str
    stderr: str
    duration_ms: int
    timed_out: bool = False

    @property
    def ok(self) -> bool:
        return self.exit_code == 0


def _exec_body(cmd, stdin, env, cwd, timeout) -> dict:
    return {
        "cmd": list(cmd),
        "stdin": stdin,
        "env": [f"{k}={v}" for k, v in (env or {}).items()],
        "dir": cwd,
        "timeout_ms": int(timeout * 1000),
    }


def _result(d: dict) -> ExecResult:
    return ExecResult(d["exit_code"], d["stdout"], d["stderr"], d["duration_ms"], d.get("timed_out", False))


class Job:
    def __init__(self, vm: VM, job_id: str):
        self.vm = vm
        self.id = job_id

    def poll(self, wait: float = 0) -> ExecResult | None:
        """The result if the job has finished (waiting up to `wait` seconds), else None."""
        d = self.vm._c._json("GET", f"/v1/vms/{_q(self.vm.id)}/jobs/{_q(self.id)}?wait={wait}s")
        return None if d["running"] else _result(d["result"])

    def wait(self) -> ExecResult:
        while True:
            r = self.poll(wait=30)
            if r is not None:
                return r

    def kill(self):
        self.vm._c._request("DELETE", f"/v1/vms/{_q(self.vm.id)}/jobs/{_q(self.id)}")

    def __repr__(self):
        return f"<Job {self.id} on {self.vm.id}>"


class Client:
    def __init__(self, url: str | None = None, timeout: float = 120):
        self.url = (url or os.environ.get("DUPE_URL") or DEFAULT_URL).rstrip("/")
        self.timeout = timeout

    def create(self, vcpus: int = 0, mem_mib: int = 0, network: bool = False) -> VM:
        body = {"vcpus": vcpus, "mem_mib": mem_mib, "network": network}
        return VM(self, self._json("POST", "/v1/vms", body))

    def get(self, vm_id: str) -> VM:
        return VM(self, self._json("GET", f"/v1/vms/{_q(vm_id)}"))

    def list(self) -> list[VM]:
        return [VM(self, d) for d in self._json("GET", "/v1/vms")]

    def snapshots(self) -> list[Snapshot]:
        return [Snapshot(self, d) for d in self._json("GET", "/v1/snapshots")]

    def snapshot(self, snap_id: str) -> Snapshot:
        return Snapshot(self, self._json("GET", f"/v1/snapshots/{_q(snap_id)}"))

    def info(self) -> dict:
        return self._json("GET", "/v1/info")

    def _json(self, method: str, path: str, body=None):
        data = None if body is None else json.dumps(body).encode()
        raw = self._request(method, path, data, {"Content-Type": "application/json"})
        return json.loads(raw) if raw else None

    def _request(self, method: str, path: str, data: bytes | None = None, headers=None) -> bytes:
        req = urllib.request.Request(self.url + path, data=data, method=method, headers=headers or {})
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                return resp.read()
        except urllib.error.HTTPError as e:
            raw = e.read()
            try:
                msg = json.loads(raw)["error"]
            except (ValueError, KeyError):
                msg = raw.decode(errors="replace")
            raise DupeError(e.code, msg) from None


class VM:
    def __init__(self, client: Client, data: dict):
        self._c = client
        self._update(data)

    def _update(self, data: dict):
        self.id: str = data["id"]
        self.state: str = data["state"]
        self.ip: str | None = data.get("ip")
        self.snapshot_id: str | None = data.get("snapshot_id")
        self.ready_ms: float = data.get("ready_ms", 0)
        self.data = data

    def __repr__(self):
        return f"<VM {self.id} {self.state}>"

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        self.destroy()

    def exec(self, *cmd: str, stdin: str = "", env: dict | None = None,
             cwd: str = "", timeout: float = 0) -> ExecResult:
        body = _exec_body(cmd, stdin, env, cwd, timeout)
        return _result(self._c._json("POST", f"/v1/vms/{_q(self.id)}/exec", body))

    def start(self, *cmd: str, stdin: str = "", env: dict | None = None,
              cwd: str = "", timeout: float = 0) -> Job:
        """Run a command in the background. If the VM is forked while the
        job runs, the job keeps running in every clone under the same id."""
        body = _exec_body(cmd, stdin, env, cwd, timeout)
        d = self._c._json("POST", f"/v1/vms/{_q(self.id)}/jobs", body)
        return Job(self, d["id"])

    def job(self, job_id: str) -> Job:
        return Job(self, job_id)

    def sh(self, script: str, **kw) -> ExecResult:
        return self.exec("sh", "-c", script, **kw)

    def write(self, path: str, content: str | bytes, mode: int = 0o644):
        if isinstance(content, str):
            content = content.encode()
        q = urllib.parse.urlencode({"path": path, "mode": format(mode, "o")})
        self._c._request("PUT", f"/v1/vms/{_q(self.id)}/files?{q}", content)

    def read(self, path: str) -> bytes:
        q = urllib.parse.urlencode({"path": path})
        return self._c._request("GET", f"/v1/vms/{_q(self.id)}/files?{q}")

    def snapshot(self) -> Snapshot:
        return Snapshot(self._c, self._c._json("POST", f"/v1/vms/{_q(self.id)}/snapshot"))

    def fork(self, count: int = 1, keep: bool = False) -> list[VM]:
        d = self._c._json("POST", f"/v1/vms/{_q(self.id)}/fork", {"count": count, "keep": keep})
        return [VM(self._c, v) for v in d["vms"]]

    def pause(self):
        self._update(self._c._json("POST", f"/v1/vms/{_q(self.id)}/pause"))

    def resume(self):
        self._update(self._c._json("POST", f"/v1/vms/{_q(self.id)}/resume"))

    def destroy(self):
        try:
            self._c._request("DELETE", f"/v1/vms/{_q(self.id)}")
        except DupeError as e:
            if e.status != 404:
                raise
        self.state = "destroyed"


class Snapshot:
    def __init__(self, client: Client, data: dict):
        self._c = client
        self.id: str = data["id"]
        self.vm_id: str = data["vm_id"]
        self.took_ms: float = data.get("took_ms", 0)
        self.data = data

    def __repr__(self):
        return f"<Snapshot {self.id} of {self.vm_id}>"

    def restore(self, count: int = 1) -> list[VM]:
        d = self._c._json("POST", f"/v1/snapshots/{_q(self.id)}/restore", {"count": count})
        return [VM(self._c, v) for v in d]

    def delete(self):
        self._c._request("DELETE", f"/v1/snapshots/{_q(self.id)}")


def _q(s: str) -> str:
    return urllib.parse.quote(s, safe="")
