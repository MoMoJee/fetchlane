import { expect, test } from '@playwright/test';
import type { components } from '../src/api/generated';

test('administrator reads Surge health and follows a queued node switch', async ({ page }) => {
  type Health = components['schemas']['SurgeAdminHealth'];
  const currentID = `vt-${'a'.repeat(64)}`;
  const targetID = `vt-${'b'.repeat(64)}`;
  const now = new Date().toISOString();
  let requestID: string | undefined;
  let verified = false;
  const task = 'a'.repeat(32);
  const race = 'b'.repeat(32);
  await page.route('**/api/v1/admin/overview', async (route) => {
    const response = await route.fetch();
    const body = await response.json();
    const occupants = verified ? [] : [
      { owner_id: 'owner-a', owner_name: '主路用户', task_id: task, state: 'cancel_requested', race: false },
      { owner_id: 'owner-b', owner_name: '竞速用户', task_id: race, state: 'stopping', race: true },
    ];
    body.downloaders.push({ id: 'surge', available: true, running: occupants.length, slots: 10, configured_slots: 10,
      queued: 1, ready: 0, failed: 0, slot_occupants: occupants });
    await route.fulfill({ response, json: body });
  });
  await page.route('**/api/v1/admin/downloaders/surge/health', async (route) => {
    const health: Health = {
      summary: { pool: requestID && !verified ? 'switching' : 'healthy', session: 'valid', proxy: 'available', configured_candidates: 2, sampled_at: now, reason: 'ready' },
      current_node_id: verified ? targetID : currentID,
      current_node: verified ? '备选节点' : '起始节点',
      session_checked_at: now,
      nodes: [
        { id: currentID, displayName: '起始节点', region: 'HK', candidate: true, active: !verified, health: 'healthy', checkedAt: now, reason: 'proxy_probe_passed', evidence: 'proxy_https' },
        { id: targetID, displayName: '备选节点', region: 'SG', candidate: true, active: verified, health: verified ? 'healthy' : 'unknown', checkedAt: verified ? now : null, reason: verified ? 'proxy_probe_passed' : 'not_verified', evidence: verified ? 'proxy_https' : '' },
      ],
      can_switch: !requestID,
      dispatch_paused: !!requestID && !verified,
      ...(requestID && { operation: { id: requestID, mode: 'manual', state: verified ? 'succeeded' : 'draining', reason: verified ? 'proxy_verified' : 'draining_attempts', target_node_id: targetID, previous_node_id: currentID, actual_node_id: verified ? targetID : '', created_at: 1000, finished_at: verified ? 1001 : null } }),
    };
    await route.fulfill({ json: health });
  });
  await page.route('**/api/v1/admin/downloaders/surge/node-switch', async (route) => {
    const request = route.request();
    expect(request.method()).toBe('POST');
    expect(request.headers()['x-csrf-token']).toBeTruthy();
    const payload = request.postDataJSON();
    expect(payload.node_id).toBe(targetID);
    expect(payload.id).toMatch(/^[0-9a-f]{32}$/);
    requestID = payload.id;
    await route.fulfill({ status: 202, json: { id: requestID } });
  });
  await page.goto('/login');
  await page.getByLabel('本地账号').fill('fixture-admin');
  await page.getByLabel('密码').fill('fixture-admin-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await page.getByRole('link', { name: '管理', exact: true }).click();
  await page.getByRole('link', { name: '下载器', exact: true }).click();
  const slots = page.getByRole('table', { name: 'Surge 槽位明细' });
  await expect(slots.getByRole('row', { name: /主路用户.*主路.*取消中/ })).toBeVisible();
  await expect(slots.getByRole('row', { name: /竞速用户.*竞速.*取消中/ })).toBeVisible();
  await expect(slots.getByRole('link', { name: race })).toHaveAttribute('href', `/admin/tasks/${race}`);
  await page.setViewportSize({ width: 375, height: 812 });
  await expect(slots.getByRole('link', { name: task })).toBeVisible();
  expect(await slots.evaluate((table) => table.getBoundingClientRect().right)).toBeLessThanOrEqual(375);
  await page.setViewportSize({ width: 1280, height: 800 });
  const control = page.getByRole('region', { name: 'ViewTurbo 节点与会话' });
  await expect(control).toContainText('起始节点 · HK');
  await expect(control).toContainText('会话有效');
  await expect(control.getByRole('row', { name: /备选节点.*未验证/ })).toBeVisible();
  await control.getByRole('combobox', { name: '目标节点' }).selectOption(targetID);
  await control.getByRole('button', { name: '切换节点' }).click();
  await expect(control.getByRole('status')).toContainText('等待在途任务退出');
  verified = true;
  await expect(control.getByRole('status')).toContainText('实际节点 备选节点', { timeout: 10_000 });
  await expect(control).toContainText('备选节点 · SG');
  await expect(slots).toHaveCount(0, { timeout: 10_000 });
});
