"""Exercise real Panel requests, Docker containers and an ext4 quota mount in CI."""
import ctypes
import json
import os
from pathlib import Path
import subprocess
import sys
import time
import urllib.error
import urllib.request

MIB = 1024 * 1024
PANEL = "http://127.0.0.1:48080"
TIERS = (
    ("Locker", 2048, 100, 10240),
    ("Safe", 4096, 200, 20480),
    ("Reserve", 8192, 400, 40960),
    ("Vault", 16384, 800, 81920),
)


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def run(*command, data=None, check=True):
    return subprocess.run(command, input=data, text=True, capture_output=True, check=check, timeout=30)


def wait_for(description, probe, seconds=100):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        value = probe()
        if value:
            return value
        time.sleep(1)
    raise RuntimeError(f"Timed out waiting for {description}")


class QuotaRecord(ctypes.Structure):
    _fields_ = [
        ("hard_kib", ctypes.c_uint64), ("soft_kib", ctypes.c_uint64),
        ("used_bytes", ctypes.c_uint64), ("hard_inodes", ctypes.c_uint64),
        ("soft_inodes", ctypes.c_uint64), ("used_inodes", ctypes.c_uint64),
        ("block_time", ctypes.c_uint64), ("inode_time", ctypes.c_uint64),
        ("valid", ctypes.c_uint32),
    ]


def kernel_quota(volume):
    project = int(run("lsattr", "-p", "-d", str(volume)).stdout.split()[0])
    require(project > 0, f"{volume.name} has no project ID")
    quota = QuotaRecord()
    libc = ctypes.CDLL(None, use_errno=True)
    # Linux x86_64 quotactl_fd, Q_GETQUOTA with PRJQUOTA. The hosted job is x86_64.
    fd = os.open(volume, os.O_DIRECTORY | os.O_RDONLY)
    try:
        rv = libc.syscall(443, fd, (0x800007 << 8) | 2, project, ctypes.byref(quota))
    finally:
        os.close(fd)
    require(rv == 0, f"Cannot read project quota (errno {ctypes.get_errno()})")
    return project, quota.hard_kib * 1024, quota.hard_inodes


class Acceptance:
    def __init__(self, root):
        self.root = root
        self.config = json.loads((root / "fixtures.json").read_text())

    def request(self, api, path, method="GET", body=None):
        request = urllib.request.Request(
            f"{PANEL}/api/{api}{path}",
            data=json.dumps(body).encode() if body is not None else None,
            headers={
                "Authorization": f"Bearer {self.config[api]}",
                "Accept": "application/vnd.pterodactyl.v1+json",
                "Content-Type": "application/json",
            },
            method=method,
        )
        try:
            with urllib.request.urlopen(request, timeout=35) as response:
                data = response.read()
                return json.loads(data) if data else None
        except urllib.error.HTTPError as error:
            details = error.read().decode(errors="replace")
            raise RuntimeError(f"{method} {path} returned HTTP {error.code}: {details[:1400]}") from None

    def volume(self, server):
        return self.root / "ext4" / "volumes" / server["uuid"]

    def inspect(self, server):
        return json.loads(run("docker", "inspect", server["uuid"]).stdout)[0]

    def execute(self, server, script, check=True):
        return run("docker", "exec", "-w", "/home/container", server["uuid"], "/bin/sh", "-c", script, check=check)

    def application(self, server, suffix="", method="GET", body=None):
        return self.request("application", f"/servers/{server['id']}{suffix}", method, body)

    def client(self, server, suffix, method="GET", body=None):
        return self.request("client", f"/servers/{server['identifier']}{suffix}", method, body)

    def installed(self, server):
        current = self.application(server)["attributes"]
        state = current["status"]
        require(state not in ("install_failed", "reinstall_failed"), f"{server['name']}: Panel reports {state}")
        return state is None

    def power(self, server, signal):
        self.client(server, "/power", "POST", {"signal": signal})
        wanted = signal == "start"
        wait_for(f"{server['name']} running={wanted}", lambda: self.inspect(server)["State"]["Running"] == wanted)

    def create_with_panel(self, tier, allocation):
        name, ram, cpu, disk = tier
        return self.request("application", "/servers", "POST", {
            "name": name,
            "user": self.config["owner_id"],
            "egg": self.config["egg"],
            "docker_image": self.config["image"],
            "startup": "sleep 600",
            "environment": {},
            "oom_disabled": False,
            "feature_limits": {"backups": 1, "databases": 1, "allocations": 1},
            "limits": {"memory": ram, "swap": 0, "disk": disk, "io": 500, "cpu": cpu},
            "allocation": {"default": allocation},
        })["attributes"]

    def create(self, tier, allocation):
        name, ram, cpu, disk = tier
        server = self.create_with_panel(tier, allocation)
        wait_for(f"{name} installation", lambda: self.installed(server))
        install_proof = self.volume(server) / "install-proof"
        require(install_proof.exists() and install_proof.read_text() == "installed\n",
                f"{name}: install script did not write to the assigned volume")
        project, hard_bytes, inodes = kernel_quota(self.volume(server))
        require((hard_bytes, inodes) == (disk * MIB, 96), f"{name}: incorrect kernel storage quota")
        self.power(server, "start")
        container = self.inspect(server)
        pid = container["State"]["Pid"]
        require(Path(f"/proc/{pid}/ns/user").readlink() != Path("/proc/self/ns/user").readlink(),
                f"{name}: game container did not get a remapped user namespace")
        cgroup_path = Path(f"/proc/{pid}/cgroup").read_text().strip().removeprefix("0::/")
        require(cgroup_path.startswith("hostvault.slice/"), f"{name}: missing zero-swap parent")
        cgroup = Path("/sys/fs/cgroup") / cgroup_path
        expected = {"cpu.max": f"{cpu * 1000} 100000", "memory.max": str(ram * MIB),
                    "pids.max": "512"}
        for filename, value in expected.items():
            observed = (cgroup / filename).read_text().strip()
            require(observed == value, f"{name}: {filename} was {observed}, expected {value}")
        swap_limits = [
            value.read_text().strip()
            for parent in (cgroup, *cgroup.parents)
            if (value := parent / "memory.swap.max").is_file()
        ]
        require("0" in swap_limits and (cgroup / "memory.swap.current").read_text().strip() == "0",
                f"{name}: the container lacks an effective zero-swap limit")
        require(not container["HostConfig"].get("OomKillDisable"), f"{name}: OOM killer is disabled")
        self.execute(server, "printf 'game can write' > game-proof")
        print(f"PASS {name}: Panel install, game write, kernel quota and live cgroup limits")
        return server, project

    def sftp(self, server, batch, check=True):
        user = f"{self.config['owner_username']}.{server['identifier']}"
        return run("sftp", "-q", "-b", "-", "-P", "42022", "-o", "BatchMode=yes",
                   "-o", "IdentitiesOnly=yes", "-o", "StrictHostKeyChecking=yes",
                   "-o", f"UserKnownHostsFile={self.root / 'known_hosts'}",
                   "-i", str(self.root / "id_ed25519"), f"{user}@127.0.0.1",
                   data=batch, check=check)

    def bounded_pressure(self, server, neighbor, project):
        self.application(server, "/build", "PATCH", {
            "allocation": server["allocation"], "memory": 2048, "swap": 0,
            "disk": 8, "io": 500, "cpu": 100,
            "feature_limits": {"databases": 1, "allocations": 1, "backups": 1},
        })
        wait_for("the temporary 8 MiB cap",
                 lambda: kernel_quota(self.volume(server)) == (project, 8 * MIB, 96))
        result = self.execute(server, "dd if=/dev/zero of=temporary-fill bs=1M count=12", check=False)
        require(result.returncode != 0 and "quota exceeded" in result.stderr.lower(),
                f"Game did not reach the expected hard byte limit: {result.stderr.strip()}")
        self.execute(neighbor, "printf 'neighbor remains writable' > neighbor-proof")
        self.execute(server, "rm -f temporary-fill")
        result = self.execute(server, "mkdir inode-fixtures; for i in $(seq 1 120); do touch inode-fixtures/\"$i\" || exit 1; done", check=False)
        require(result.returncode != 0 and "quota exceeded" in result.stderr.lower(),
                f"Game did not reach the expected hard inode limit: {result.stderr.strip()}")
        payload = self.root / "payload"
        payload.write_text("fixture payload\n")
        result = self.sftp(server, f"put {payload} blocked-upload\n", check=False)
        require(result.returncode != 0 and not (self.volume(server) / "blocked-upload").exists(),
                "SFTP accepted a new file after the project reached its inode cap")
        self.execute(server, "rm -r inode-fixtures")
        self.sftp(server, f"put {payload} upload-proof\n")
        require((self.volume(server) / "upload-proof").read_bytes() == payload.read_bytes(),
                "SFTP upload did not preserve the fixture payload")
        print("PASS bounded byte and inode refusal, SFTP refusal and recovery, independent neighboring writes")

    def reinstall_and_restore(self, server, project):
        self.power(server, "kill")
        backup = self.client(server, "/backups", "POST", {"name": "Quota fixture backup"})["attributes"]["uuid"]
        wait_for("local backup", lambda: self.client(server, f"/backups/{backup}")["attributes"]["is_successful"])
        payload = self.root / "payload"
        payload.write_text("changed after backup\n")
        self.sftp(server, f"put {payload} upload-proof\n")
        self.application(server, "/reinstall", "POST")
        proof = self.volume(server) / "install-proof"
        wait_for("reinstall marker", lambda: proof.read_text() == "installed\ninstalled\n")
        wait_for("Panel reinstall completion", lambda: self.installed(server))
        require(kernel_quota(self.volume(server)) == (project, 8 * MIB, 96),
                "Reinstall lost the project assignment or quota")
        before = self.volume(server).stat().st_ino
        self.client(server, f"/backups/{backup}/restore", "POST", {"truncate": True})
        uploaded = self.volume(server) / "upload-proof"
        def restored_contents():
            try:
                return uploaded.read_text() == "fixture payload\n"
            except FileNotFoundError:
                return False

        wait_for("restored file contents", restored_contents)
        wait_for("Panel restore completion", lambda: self.installed(server))
        require(self.volume(server).stat().st_ino == before, "Restore replaced the quota-bearing directory")
        require(kernel_quota(self.volume(server)) == (project, 8 * MIB, 96),
                "Restore lost the project assignment or quota")
        self.power(server, "start")
        self.execute(server, "printf 'writable after restore' > restored-game-proof")
        result = self.execute(server, "dd if=/dev/zero of=restore-fill bs=1M count=12", check=False)
        require(result.returncode != 0 and "quota exceeded" in result.stderr.lower(),
                "Game could write past the restored hard byte limit")
        print("PASS Panel reinstall and truncate-and-restore, with quota and game writes verified afterward")

    def rejected_installation(self, allocation):
        server = self.create_with_panel(("Failing installer", 2048, 100, 8), allocation)

        def failed():
            status = self.application(server)["attributes"]["status"]
            require(status is not None, "A nonzero installer exit was reported as successful")
            return status == "install_failed"

        wait_for("Panel install failure after exit 23", failed)
        require(not (self.volume(server) / "install-proof").exists(),
                "The deliberately failed installer ran past its exit")
        print("PASS Panel reports a nonzero quota-managed installer exit as an installation failure")

    def run(self):
        def wings_ready():
            try:
                urllib.request.urlopen("http://127.0.0.1:48081/api/system", timeout=2).close()
                return True
            except urllib.error.HTTPError as error:
                return error.code == 401
            except urllib.error.URLError:
                return False

        wait_for("Wings API", wings_ready, seconds=45)
        host_keys = run("ssh-keyscan", "-T", "5", "-t", "ed25519", "-p", "42022", "127.0.0.1").stdout
        require(host_keys.strip(), "Wings did not publish an SFTP host key")
        (self.root / "known_hosts").write_text(host_keys)
        checks = [
            self.create(tier, allocation)
            for tier, allocation in zip(TIERS, self.config["allocations"][:-1], strict=True)
        ]
        projects = {project for _, project in checks}
        require(len(projects) == len(TIERS), "Servers were not assigned distinct projects")
        locker, project = checks[0]
        self.bounded_pressure(locker, checks[1][0], project)
        self.reinstall_and_restore(locker, project)
        self.rejected_installation(self.config["allocations"][-1])
        print("PASS full disposable Panel and Docker quota acceptance")


if __name__ == "__main__":
    Acceptance(Path(sys.argv[1])).run()
