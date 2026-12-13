#!/usr/bin/env node
import assert from 'node:assert/strict';
import { createHash, randomUUID } from 'node:crypto';
import { readFile, writeFile } from 'node:fs/promises';
import { createRequire } from 'node:module';
import { basename } from 'node:path';
import { Readable } from 'node:stream';
import { setTimeout as sleep } from 'node:timers/promises';
import { parseArgs } from 'node:util';

const healthPath = '/api/v1/admin/downloaders/surge/health';
const switchPath = '/api/v1/admin/downloaders/surge/node-switch';
const nodeID = /^vt-[a-f0-9]{64}$/;
const id32 = /^[a-f0-9]{32}$/;
const sha256 = /^[a-f0-9]{64}$/i;

function origin(raw, label) {
  const url = new URL(raw);
  assert(url.protocol === 'https:' || (url.protocol === 'http:' && ['127.0.0.1', '[::1]', 'localhost'].includes(url.hostname)), `${label} requires HTTPS or loopback HTTP`);
  assert(url.pathname === '/' && !url.username && !url.password && !url.search && !url.hash, `${label} must be an origin`);
  return url.origin;
}

function fresh(value) {
  const age = Date.now() - Date.parse(value);
  return age >= -5_000 && age <= 90_000;
}

function fixture(spec, label) {
  assert(spec && Number.isSafeInteger(spec.bytes) && spec.bytes > 0 && sha256.test(spec.sha256), `${label} requires positive bytes and SHA-256`);
  const url = new URL(spec.url);
  assert(['https:', 'http:'].includes(url.protocol) && !url.username && !url.password && !url.hash, `${label} requires an HTTP(S) download URL`);
  return { url: url.href, bytes: spec.bytes, sha256: spec.sha256.toLowerCase() };
}

async function waitFor(label, duration, probe) {
  const until = Date.now() + duration;
  while (Date.now() < until) {
    const result = await probe();
    if (result) return result;
    await sleep(500);
  }
  throw new Error(`timed out waiting for ${label}`);
}

async function upstream(base, route, token) {
  const response = await fetch(base + route, {
    redirect: 'error', signal: AbortSignal.timeout(8_000),
    headers: token ? { Authorization: `Bearer ${token}` } : {},
  });
  assert(response.ok, `GET ${route} returned HTTP ${response.status}`);
  return response.json();
}

function requireReady(status, expected) {
  assert(status.ready === true && status.currentNodeId === expected && fresh(status.sampledAt), 'ViewTurbo has not verified the expected active exit');
  assert.equal(status.sessionStatus, 'authenticated', 'ViewTurbo session has no current authentication evidence');
}

// Request cookies stay in the Playwright context. Reports include evidence IDs and
// hashes without recording credentials, source URLs, or node display names.
async function json(ctx, method, route, data, headers = {}, code = 200) {
  const response = await ctx.request.fetch(route, { method, data, headers, maxRedirects: 0, timeout: 12_000 });
  try {
    assert.equal(response.status(), code, `${method} ${route.split('?')[0]} returned HTTP ${response.status()}`);
    return await response.json();
  } finally { await response.dispose(); }
}

async function createTask(ctx, write, spec) {
  const data = {
    source: { kind: 'url', url: spec.url },
    selection: { mode: 'manual', downloader_id: 'surge' },
    options: { expected_sha256: spec.sha256 },
  };
  const headers = { ...write, 'Idempotency-Key': randomUUID() };
  const first = await json(ctx, 'POST', '/api/v1/tasks', data, headers, 202);
  assert(id32.test(first.id), 'task has no stable ID');
  const repeat = await json(ctx, 'POST', '/api/v1/tasks', data, headers, 202);
  assert.equal(repeat.id, first.id, 'idempotent request returned a different task ID');
  return first.id;
}

function activeTask(task, id) {
  assert.equal(task.id, id, 'task ID changed');
  assert(!['failed', 'cancelled'].includes(task.status), `task ${id} reached ${task.status}`);
  return task;
}

async function verifyFile(ctx, base, id, spec, timeout) {
  await waitFor(`task ${id} to finish`, timeout, async () => {
    const task = activeTask(await json(ctx, 'GET', `/api/v1/tasks/${id}`), id);
    if (task.status !== 'ready') return;
    assert.equal(task.downloader_id, 'surge', 'task was delivered from another downloader');
    return task;
  });
  const files = await json(ctx, 'GET', `/api/v1/files?task_id=${id}`);
  assert(files.items.length === 1 && !files.next_cursor, `task ${id} must publish exactly one file`);
  const [file] = files.items;
  assert(id32.test(file.id), 'invalid published file ID');
  assert.equal(file.sha256, spec.sha256, 'metadata digest mismatch');
  assert.equal(Number(file.bytes), spec.bytes, 'metadata size mismatch');
  const cookies = await ctx.cookies(base);
  const content = await fetch(`${base}/api/v1/files/${file.id}/content`, {
    redirect: 'error', signal: AbortSignal.timeout(timeout),
    headers: { Cookie: cookies.map(({ name, value }) => `${name}=${value}`).join('; ') },
  });
  assert(content.ok && content.body, 'could not retrieve published file');
  const digest = createHash('sha256');
  let bytes = 0;
  for await (const chunk of Readable.fromWeb(content.body)) {
    bytes += chunk.length;
    assert(bytes <= spec.bytes, 'retrieved file exceeded expected size');
    digest.update(chunk);
  }
  assert.equal(bytes, spec.bytes, 'retrieved byte count mismatch');
  assert.equal(digest.digest('hex'), spec.sha256, 'retrieved bytes failed SHA-256');
  return { task_id: id, published_files: 1, bytes, sha256: spec.sha256 };
}

async function audit(ctx, action, id) {
  let cursor = '';
  do {
    const response = await json(ctx, 'GET', `/api/v1/admin/audit?action=${action}${cursor ? `&before=${cursor}` : ''}`);
    const matched = response.items.filter((entry) => entry.subject_id === id);
    if (matched.length) return matched;
    cursor = response.next_cursor;
  } while (cursor);
  return [];
}

async function panelReady(ctx, panel, snapshot, expected, timeout) {
  const active = snapshot.nodes.find((node) => node.id === expected);
  assert(snapshot.current_node_id === expected && active?.active && active.candidate && active.displayName && active.region && active.health === 'healthy', 'FetchLane did not confirm the active configured node, region and health');
  assert.equal(snapshot.summary.proxy, 'available');
  assert.equal(snapshot.summary.session, 'valid');
  assert(!snapshot.dispatch_paused && fresh(snapshot.summary.sampled_at), 'FetchLane dispatch is paused or the sample is stale');
  await panel.getByRole('table', { name: 'ViewTurbo 候选健康' }).waitFor({ state: 'visible', timeout });
  await waitFor('node, proxy and session in administrator UI', timeout, async () => {
    const text = await panel.innerText();
    const rows = await panel.getByRole('row').allTextContents();
    const proxy = await panel.locator('dl > div').evaluateAll((fields) => fields.find((field) => field.querySelector('dt')?.textContent === '代理')?.querySelector('dd')?.textContent);
    return text.includes(`${active.displayName} · ${active.region}`) && proxy === '可用' && text.includes('会话有效') &&
      rows.some((row) => row.includes(active.displayName) && row.includes('（当前）') && row.includes('可用'));
  });
  const capabilities = await json(ctx, 'GET', '/api/v1/downloaders');
  assert(capabilities.items.some((item) => item.id === 'surge' && item.available), 'Surge dispatch is still unavailable');
}

async function switchNode(ctx, page, panel, target, timeout, onAccepted) {
  const select = panel.getByRole('combobox', { name: '目标节点' });
  await select.selectOption(target, { timeout });
  const [response] = await Promise.all([
    page.waitForResponse((res) => new URL(res.url()).pathname === switchPath && res.request().method() === 'POST', { timeout: 15_000 }),
    panel.getByRole('button', { name: '切换节点' }).click(),
  ]);
  assert.equal(response.status(), 202, `administrator UI switch returned HTTP ${response.status()}`);
  const accepted = await response.json();
  assert(id32.test(accepted.id) && accepted.target_node_id === target, 'switch response does not match the browser request');
  await onAccepted(accepted.id);
  return waitFor(`switch ${accepted.id} and dispatch recovery`, timeout, async () => {
    const snapshot = await json(ctx, 'GET', healthPath);
    if (snapshot.operation?.id !== accepted.id) return;
    assert(!['failed', 'restored'].includes(snapshot.operation.state), `switch ${accepted.id} ended in ${snapshot.operation.state}`);
    if (snapshot.operation.state === 'succeeded' && !snapshot.dispatch_paused) return snapshot;
  });
}

async function main() {
  const { values: args } = parseArgs({ options: {
    base: { type: 'string' }, view: { type: 'string' }, commit: { type: 'string' },
    mode: { type: 'string', default: 'preflight' }, manifest: { type: 'string' },
    report: { type: 'string' }, timeout: { type: 'string', default: '600' },
    'confirm-isolated': { type: 'boolean' }, headed: { type: 'boolean' }, help: { type: 'boolean' },
  } });
  if (args.help) {
    console.log(`${basename(process.argv[1])} --base FETCHLANE --view VIEWTURBO --commit FULL_SHA --report REPORT [--mode preflight|manual|failover --manifest FILE --confirm-isolated]`);
    return;
  }
  assert(args.base && args.view && args.report && /^[a-f0-9]{40}$/.test(args.commit), 'use --help for required arguments');
  assert(['preflight', 'manual', 'failover'].includes(args.mode), 'unknown mode');
  const timeout = Number(args.timeout) * 1000;
  assert(Number.isSafeInteger(timeout) && timeout >= 15_000 && timeout <= 3_600_000, 'timeout must be 15–3600 seconds');
  const base = origin(args.base, 'FetchLane');
  const view = origin(args.view, 'ViewTurbo');
  const readToken = process.env.VIEWTURBO_READ_TOKEN;
  const username = process.env.FETCHLANE_ADMIN_USERNAME;
  const password = process.env.FETCHLANE_ADMIN_PASSWORD;
  assert(readToken && username && password, 'inject VIEWTURBO_READ_TOKEN and FetchLane local administrator credentials');
  const report = { format: 1, commit: args.commit, mode: args.mode, started_at: new Date().toISOString(), status: 'started', operations: [], tasks: [] };
  await writeFile(args.report, JSON.stringify(report, null, 2) + '\n', { flag: 'wx', mode: 0o600 });
  const persist = () => writeFile(args.report, JSON.stringify(report, null, 2) + '\n');
  let browser;
  try {
    const build = await upstream(base, '/api/v1/version');
    assert.equal(build.commit, args.commit, 'candidate build commit mismatch');
    await upstream(base, '/readyz');
    const capabilities = await upstream(view, '/v1/capabilities', readToken);
    const initial = await upstream(view, '/v1/status', readToken);
    report.capabilities = { version: capabilities.nodeOperationVersion ?? 0, manual: capabilities.nodeSwitch === true, failover: capabilities.nodeFailover === true };
    report.upstream_sample = { node_id: initial.currentNodeId ?? null, sampled_at: initial.sampledAt, ready: initial.ready === true, session: initial.sessionStatus ?? 'unknown' };
    assert.equal(capabilities.apiVersion, 'v1');
    assert(capabilities.capabilities.includes('status') && capabilities.nodes === true, 'ViewTurbo does not expose the node status contract');
    let manifest;
    if (args.mode !== 'preflight') {
      assert(args['confirm-isolated'] && args.manifest, 'mutation requires --confirm-isolated and --manifest');
      assert(report.capabilities.version === 1 && report.capabilities[args.mode], 'ViewTurbo has not advertised the operation for this mode');
      manifest = JSON.parse(await readFile(args.manifest, 'utf8'));
      if (args.mode === 'manual') assert(nodeID.test(manifest.target_node_id), 'manifest target_node_id is invalid');
      else assert(nodeID.test(manifest.expected_recovery_node_id) && manifest.expected_recovery_node_id !== initial.currentNodeId, 'manifest must identify a different expected backup node');
      requireReady(initial, initial.currentNodeId);
      assert(nodeID.test(initial.currentNodeId), 'ViewTurbo has no stable active node');
    }
    const here = createRequire(import.meta.url);
    const repo = createRequire(new URL('../web/package.json', import.meta.url));
    let driver;
    try { driver = here('playwright'); } catch (error) {
      if (error.code !== 'MODULE_NOT_FOUND') throw error;
      driver = repo('playwright');
    }
    browser = await driver.chromium.launch({ headless: !args.headed });
    const ctx = await browser.newContext({ baseURL: base });
    const page = await ctx.newPage();
    await page.goto('/login');
    await page.getByLabel('本地账号').fill(username);
    await page.getByLabel('密码').fill(password);
    await page.getByRole('button', { name: '使用本地账号登录' }).click();
    await page.getByRole('link', { name: '管理', exact: true }).click();
    await page.getByRole('link', { name: '下载器', exact: true }).click();
    const panel = page.getByRole('region', { name: 'ViewTurbo 节点与会话' });
    await panel.waitFor({ timeout: 20_000 });
    const session = await json(ctx, 'GET', '/api/v1/session');
    const write = { Origin: base, 'X-CSRF-Token': session.csrf };
    const before = await json(ctx, 'GET', healthPath);
    if (args.mode === 'preflight') {
      const labels = { available: '可用', unavailable: '不可用', unknown: '无法确认' };
      const proxy = panel.locator('dl > div').filter({ has: page.getByText('代理', { exact: true }) });
      await proxy.waitFor({ timeout: 15_000 });
      await waitFor('proxy status in administrator UI', 15_000, async () => (await proxy.textContent({ timeout: 2_000 })).includes(labels[before.summary.proxy] ?? '未配置此路径'));
      if (initial.ready && nodeID.test(initial.currentNodeId)) await panelReady(ctx, panel, before, initial.currentNodeId, 15_000);
      report.fetchlane = { can_switch: before.can_switch, pool: before.summary.pool, proxy: before.summary.proxy, session: before.summary.session, configured_candidates: before.summary.configured_candidates };
      report.status = 'preflight_passed';
      return;
    }
    assert(!before.dispatch_paused, 'a node operation already holds the dispatch gate');
    await panelReady(ctx, panel, before, initial.currentNodeId, 15_000);
    const baseline = (await json(ctx, 'GET', '/api/v1/quota')).reserved_bytes;
    assert.equal(Number(baseline), 0, 'acceptance user already has reserved downloads');
    const verifyExit = async (snapshot, expected) => {
      await panel.getByRole('status').filter({ hasText: '已完成' }).filter({ hasText: '实际节点' }).waitFor({ timeout: 15_000 });
      requireReady(await upstream(view, '/v1/status', readToken), expected);
      await upstream(view, '/readyz');
      await panelReady(ctx, panel, snapshot, expected, 15_000);
    };
    if (args.mode === 'manual') {
      const spec = fixture(manifest.download, 'download');
      const start = initial.currentNodeId;
      const target = manifest.target_node_id;
      assert(target !== start && before.can_switch && before.nodes.some((node) => node.id === target && node.candidate && node.health !== 'unhealthy'), 'manual target is not a selectable configured alternative');
      for (const next of [target, start]) {
        const switched = await switchNode(ctx, page, panel, next, timeout, async (id) => {
          report.operations.push({ id, target_node_id: next, accepted: true });
          await persist();
        });
        assert.equal(switched.operation.actual_node_id, next, 'operation receipt reports a different node');
        await verifyExit(switched, next);
        const events = await audit(ctx, 'surge_node_operation', switched.operation.id);
        for (const state of ['draining', 'authorized', 'succeeded']) {
          assert.equal(events.filter(({ detail }) => detail.state === state).length, 1, `expected one ${state} audit entry`);
        }
        Object.assign(report.operations.at(-1), { state: 'succeeded', actual_node_id: next, sampled_at: switched.summary.sampled_at });
        const id = await createTask(ctx, write, spec);
        const task = { task_id: id, node_id: next };
        report.tasks.push(task);
        await persist();
        Object.assign(task, await verifyFile(ctx, base, id, spec, timeout));
        await persist();
      }
    } else {
      const spec = fixture(manifest.slow_download, 'slow_download');
      assert(before.nodes.some((node) => node.id === manifest.expected_recovery_node_id && node.candidate && node.health !== 'unhealthy'), 'expected backup is outside the eligible configured candidates');
      const id = await createTask(ctx, write, spec);
      const task = { task_id: id };
      report.tasks.push(task);
      await persist();
      await waitFor(`task ${id} to start transferring`, timeout, async () => {
        const current = activeTask(await json(ctx, 'GET', `/api/v1/tasks/${id}`), id);
        assert(current.status !== 'ready', 'fault fixture finished before injection; use a longer throttled source');
        return current.status === 'running' && Number(current.received_bytes) > 0;
      });
      console.log(`INJECT_ACTIVE_EXIT_FAULT task=${id} at=${new Date().toISOString()}`);
      const recovered = await waitFor('verified failover to a different node', timeout, async () => {
        activeTask(await json(ctx, 'GET', `/api/v1/tasks/${id}`), id);
        const value = await json(ctx, 'GET', healthPath);
        const op = value.operation;
        if (!op || op.mode !== 'failover' || op.id === before.operation?.id) return;
        if (!report.operations.length) {
          report.operations.push({ id: op.id, mode: 'failover' });
          await persist();
        }
        assert(op.state !== 'failed' && op.state !== 'restored', `failover ${op.id} ended in ${op.state}`);
        if (op.state === 'succeeded') {
          assert.equal(op.actual_node_id, manifest.expected_recovery_node_id, 'failover did not activate the expected backup');
          return value;
        }
      });
      await verifyExit(recovered, manifest.expected_recovery_node_id);
      const requeues = await audit(ctx, 'surge_attempt_requeued', id);
      assert.equal(requeues.length, 1, 'original in-flight attempt was not stopped, reclaimed and requeued exactly once');
      assert(id32.test(requeues[0].detail.previous_attempt_id), 'requeue audit has no previous attempt ID');
      Object.assign(report.operations[0], { state: 'succeeded', actual_node_id: recovered.current_node_id, sampled_at: recovered.summary.sampled_at });
      Object.assign(task, await verifyFile(ctx, base, id, spec, timeout), { old_attempt_reclaimed: true });
    }
    await waitFor('storage reservations to return to baseline', 30_000, async () => (await json(ctx, 'GET', '/api/v1/quota')).reserved_bytes === baseline);
    report.status = 'passed';
  } catch (error) {
    report.status = 'failed';
    // Browser errors can include navigation or selectors. Emit them to the
    // operator console and keep the report suitable for sanitized handoff.
    report.error = error.name === 'AssertionError' ? error.message : error.name;
    console.error(error.message);
    process.exitCode = 1;
  } finally {
    report.finished_at = new Date().toISOString();
    try { await persist(); } finally { await browser?.close(); }
    console.log(`${report.status} (${args.mode})`);
  }
}

main().catch((error) => { console.error(error.message); process.exitCode = 1; });
