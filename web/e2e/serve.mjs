import { mkdtempSync, mkdirSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { spawn, spawnSync } from 'node:child_process';

const root = mkdtempSync(join(tmpdir(), 'fetchlane-browser-'));
const workDir = resolve(import.meta.dirname, '../..');
const configFile = join(root, 'fixture.json');
const app = join(root, process.platform === 'win32' ? 'fetchlane.exe' : 'fetchlane');
const db = join(root, 'fixture.sqlite');
const ssd = join(root, 'ssd');
const content = join(root, 'content');
mkdirSync(ssd);
mkdirSync(content);
writeFileSync(configFile, JSON.stringify({
  server: { listen: '127.0.0.1:8091', origin: 'http://127.0.0.1:8091', trusted_proxies: ['127.0.0.1/32'] },
  database: { path: db },
  storage: { ssd: { path: ssd, budget_bytes: 10485760 }, persistent: { path: content, budget_bytes: 10485760 } },
}));
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) => !key.startsWith('FETCHLANE_')));
function run(program, args, input) {
  const result = spawnSync(program, args, { cwd: workDir, input, env, stdio: ['pipe', 'inherit', 'inherit'] });
  if (result.error || result.status !== 0) throw result.error ?? new Error(`${program} exited with ${result.status}`);
}
try {
  run('go', ['build', '-tags=integration', '-o', app, './cmd/fetchlane']);
  run(app, ['migrate', 'apply', '--config', configFile]);
  run(app, ['user', 'create', '--config', configFile, '--name', 'fixture-admin', '--role', 'admin'], 'fixture-admin-password\n');
  run(app, ['user', 'create', '--config', configFile, '--name', 'fixture-user'], 'fixture-user-password\n');
  const processHandle = spawn(app, ['serve', '--config', configFile], { cwd: workDir, stdio: 'inherit', env: { ...env, FETCHLANE_TEST_FIXTURE: '1' } });
  function stop() { processHandle.kill(); }
  process.on('SIGINT', stop);
  process.on('SIGTERM', stop);
  processHandle.on('exit', (code) => { rmSync(root, { recursive: true, force: true }); process.exitCode = code ?? 0; });
} catch (error) {
  rmSync(root, { recursive: true, force: true });
  throw error;
}
