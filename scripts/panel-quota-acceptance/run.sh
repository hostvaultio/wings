#!/usr/bin/env bash
set -euo pipefail

# This script reconfigures Docker and mounts a throwaway filesystem. Its host
# lifetime is bound to a GitHub-hosted job.
[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_ENVIRONMENT:-} == github-hosted ]]
panel=${1:?Panel checkout required}
wings=${2:?Wings binary required}
suite=$(cd -- "$(dirname -- "$0")" && pwd)
scratch=$(mktemp -d /tmp/wings-panel-acceptance.XXXXXX)
mysql=wings-quota-acceptance-db
panel_pid=
wings_unit=wings-quota-acceptance

cleanup() {
    local result=$?
    trap - EXIT
    sudo systemctl stop "$wings_unit.service" 2>/dev/null || true
    if [[ -n $panel_pid ]]; then
        kill -- "-$panel_pid" 2>/dev/null || true
    fi
    docker ps -a --filter label=Service=Pterodactyl -q | xargs --no-run-if-empty docker rm -f >/dev/null || true
    docker rm -f "$mysql" >/dev/null 2>&1 || true
    if mountpoint -q "$scratch/ext4"; then
        sudo umount "$scratch/ext4" || result=1
    fi
    sudo rm -rf -- "$scratch"
    exit "$result"
}
trap cleanup EXIT
umask 077

cat <<'UNIT' | sudo tee /etc/systemd/system/hostvault.slice >/dev/null
[Slice]
MemoryAccounting=yes
MemorySwapMax=0
UNIT
sudo systemctl daemon-reload
sudo systemctl start hostvault.slice
test "$(cat /sys/fs/cgroup/hostvault.slice/memory.swap.max)" = 0

# Retain runner-supplied daemon settings that do not conflict with the fixture.
sudo python3 - <<'PY'
import json
from pathlib import Path
path = Path("/etc/docker/daemon.json")
config = json.loads(path.read_text()) if path.exists() else {}
config.update({"userns-remap": "default", "cgroup-parent": "hostvault.slice"})
config.setdefault("features", {})["containerd-snapshotter"] = False
drivers = [option for option in config.get("exec-opts", []) if not option.startswith("native.cgroupdriver=")]
config["exec-opts"] = [*drivers, "native.cgroupdriver=systemd"]
path.write_text(json.dumps(config))
PY
sudo systemctl restart docker
docker info --format '{{json .SecurityOptions}}' | grep -q '"name=userns"'
docker info --format 'Docker {{.ServerVersion}} cgroup v{{.CgroupVersion}} {{.CgroupDriver}}'
QUOTA_UID_OFFSET=$(awk -F: '$1 == "dockremap" && $3 >= 65536 {print $2; exit}' /etc/subuid)
QUOTA_GID_OFFSET=$(awk -F: '$1 == "dockremap" && $3 >= 65536 {print $2; exit}' /etc/subgid)
[[ $QUOTA_UID_OFFSET =~ ^[1-9][0-9]*$ && $QUOTA_GID_OFFSET =~ ^[1-9][0-9]*$ ]]
export QUOTA_UID_OFFSET QUOTA_GID_OFFSET

mkdir "$scratch/ext4"
# The high tier quotas are read back, not filled. The only over-limit write
# uses a small temporary cap to keep the test bounded.
truncate -s 512M "$scratch/game-volumes.img"
mkfs.ext4 -q -O quota,project "$scratch/game-volumes.img"
sudo mount -o loop,prjquota "$scratch/game-volumes.img" "$scratch/ext4"
sudo install -d -m 0700 "$scratch/ext4/volumes" "$scratch/wings-logs/install"
ssh-keygen -q -t ed25519 -N '' -f "$scratch/id_ed25519"

docker run -d --name "$mysql" --userns=host -p 127.0.0.1:43306:3306 \
    -e MYSQL_DATABASE=quota_acceptance -e MYSQL_USER=quota_fixture -e MYSQL_PASSWORD=fixture-only \
    -e MYSQL_ROOT_PASSWORD=root-fixture-only mysql:8.4.9 >/dev/null
for attempt in $(seq 1 90); do
    if docker exec "$mysql" mysql -h127.0.0.1 -uquota_fixture -pfixture-only quota_acceptance -e 'SELECT 1' >/dev/null 2>&1; then
        break
    fi
    if [[ $attempt == 90 ]]; then
        docker logs "$mysql"
        exit 1
    fi
    sleep 1
done

docker build -t wings-quota-fixture:local - <<'DOCKERFILE'
FROM docker.io/library/alpine:3.23.3
CMD ["/bin/sh", "-c", "echo ready; exec sleep 600"]
DOCKERFILE

(
    cd "$panel"
    cat > .env <<'PANEL_ENV'
APP_ENV=testing
APP_KEY=
APP_DEBUG=false
APP_URL=http://127.0.0.1:48080
APP_TIMEZONE=UTC
APP_SERVICE_AUTHOR=fixture@example.test
APP_ENVIRONMENT_ONLY=true
DB_CONNECTION=mysql
DB_HOST=127.0.0.1
DB_PORT=43306
DB_DATABASE=quota_acceptance
DB_USERNAME=quota_fixture
DB_PASSWORD=fixture-only
CACHE_DRIVER=file
SESSION_DRIVER=file
QUEUE_CONNECTION=sync
QUEUE_DRIVER=sync
MAIL_MAILER=array
APP_BACKUP_DRIVER=wings
HASHIDS_SALT=quota-fixture
PANEL_ENV
    php artisan key:generate --force
    php artisan migrate --force
    php "$suite/panel-fixtures.php" "$scratch"
)
(cd "$panel" && exec env PHP_CLI_SERVER_WORKERS=6 setsid php -S 127.0.0.1:48080 -t public public/index.php) > "$scratch/panel.log" 2>&1 &
panel_pid=$!
for attempt in $(seq 1 30); do
    if curl -sS --max-time 2 -o /dev/null http://127.0.0.1:48080; then
        break
    fi
    [[ $attempt < 30 ]]
    sleep 1
done
sudo systemd-run --unit "$wings_unit" --property 'CapabilityBoundingSet=~CAP_SYS_RESOURCE' \
    "$wings" --config "$scratch/wings.json" >/dev/null
if ! sudo python3 -u "$suite/acceptance.py" "$scratch"; then
    # This job uses only credentials generated for its loopback fixture.
    sudo journalctl -u "$wings_unit.service" -n 70 --no-pager
    if [[ -d $scratch/wings-logs/install ]]; then
        sudo find "$scratch/wings-logs/install" -maxdepth 1 -type f -exec tail -n 15 -- {} \;
    fi
    exit 1
fi
