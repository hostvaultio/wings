<?php

declare(strict_types=1);

use Illuminate\Contracts\Console\Kernel;
use phpseclib3\Crypt\PublicKeyLoader;
use Pterodactyl\Models\Allocation;
use Pterodactyl\Models\ApiKey;
use Pterodactyl\Models\Egg;
use Pterodactyl\Models\Location;
use Pterodactyl\Models\Nest;
use Pterodactyl\Models\Node;
use Pterodactyl\Models\User;
use Pterodactyl\Models\UserSSHKey;
use Pterodactyl\Services\Acl\Api\AdminAcl;

require 'vendor/autoload.php';
$app = require 'bootstrap/app.php';
$app->make(Kernel::class)->bootstrap();

$root = $argv[1] ?? throw new RuntimeException('Missing fixture directory');
if (config('app.url') !== 'http://127.0.0.1:48080' || config('database.connections.mysql.database') !== 'quota_acceptance') {
    throw new RuntimeException('Fixture creation requires the disposable local Panel database');
}

$owner = User::factory()->create(['username' => 'quota-owner']);
$admin = User::factory()->admin()->create();
$application = ApiKey::factory()->create([
    'user_id' => $admin->id,
    'r_servers' => AdminAcl::READ | AdminAcl::WRITE,
    'r_nodes' => AdminAcl::READ,
]);
$client = ApiKey::factory()->create([
    'user_id' => $owner->id,
    'key_type' => ApiKey::TYPE_ACCOUNT,
    'identifier' => ApiKey::generateTokenIdentifier(ApiKey::TYPE_ACCOUNT),
]);
$publicKey = trim(file_get_contents("$root/id_ed25519.pub"));
UserSSHKey::query()->forceCreate([
    'user_id' => $owner->id,
    'name' => 'Disposable acceptance key',
    'public_key' => $publicKey,
    'fingerprint' => PublicKeyLoader::loadPublicKey($publicKey)->getFingerprint('sha256'),
]);

$location = Location::factory()->create(['short' => 'acceptance', 'long' => 'Disposable acceptance runner']);
$node = Node::factory()->create([
    'location_id' => $location->id,
    'fqdn' => '127.0.0.1',
    'daemonListen' => 48081,
    'daemonSFTP' => 42022,
    'daemonBase' => "$root/ext4/volumes",
    'memory' => 65536,
    'disk' => 262144,
]);
$nest = Nest::factory()->create();
$image = '~wings-quota-fixture:local';
$egg = Egg::factory()->create([
    'nest_id' => $nest->id,
    'author' => 'fixture@example.test',
    'name' => 'Disposable quota fixture',
    'docker_images' => ['Alpine' => $image],
    'startup' => 'sleep 600',
    'config_files' => '{}',
    'config_logs' => '{}',
    'config_startup' => '{"done":"ready"}',
    'config_stop' => '^C',
    'script_entry' => '/bin/sh',
    'script_container' => 'docker.io/library/alpine:3.23.3',
    'script_is_privileged' => false,
    'script_install' => "set -eu\nif [ \"\$SERVER_PORT\" = 42569 ]; then exit 23; fi\nprintf 'installed\\n' >> /mnt/server/install-proof\nchmod 666 /mnt/server/install-proof\n",
]);
$allocations = [];
foreach (range(42565, 42569) as $port) {
    $allocations[] = Allocation::factory()->create([
        'node_id' => $node->id,
        'ip' => '127.0.0.1',
        'port' => $port,
    ])->id;
}

$config = $node->getConfiguration();
$config['api']['host'] = '127.0.0.1';
$config['remote'] = 'http://127.0.0.1:48080';
$config['system'] = array_replace($config['system'], [
    'root_directory' => "$root/wings-data",
    'log_directory' => "$root/wings-logs",
    'archive_directory' => "$root/archives",
    'backup_directory' => "$root/backups",
    'tmp_directory' => "$root/install",
    'project_quota_inode_limit' => 96,
    'project_quota_uid_offset' => (int) getenv('QUOTA_UID_OFFSET'),
    'project_quota_gid_offset' => (int) getenv('QUOTA_GID_OFFSET'),
    'machine_id' => ['enabled' => false],
    'sftp' => ['bind_address' => '127.0.0.1', 'bind_port' => 42022],
]);
$config['docker'] = [
    'container_pid_limit' => 512,
    'overhead' => ['override' => true, 'default_multiplier' => 1.0],
];
$config['ignore_panel_config_updates'] = true;
$file = static fn (string $name, array $data): int|false => file_put_contents(
    "$root/$name",
    json_encode($data, JSON_THROW_ON_ERROR | JSON_PRETTY_PRINT | JSON_UNESCAPED_SLASHES)
);
$file('wings.json', $config);
$file('fixtures.json', [
    'application' => $application->identifier . decrypt($application->token),
    'client' => $client->identifier . decrypt($client->token),
    'owner_id' => $owner->id,
    'owner_username' => $owner->username,
    'egg' => $egg->id,
    'image' => $image,
    'allocations' => $allocations,
]);
