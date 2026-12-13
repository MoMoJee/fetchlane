import { expect, test } from '@playwright/test';
import type { components } from '../src/api/generated';

test('smart task displays the real leader, stops one route, then shows the delivered winner', async ({ page }) => {
  const id = 'routing-browser-test';
  const endpoint = `/api/v1/tasks/${id}`;
  const now = Math.floor(Date.now() / 1000);
  let stopped = false;
  let ready = false;
  const routes = (): components['schemas']['Task'] => ({
    id, title: 'Browser sample.iso', status: ready ? 'ready' : 'running', downloader_id: ready ? 'xunlei' : 'surge',
    progress: ready ? 100 : 10, created_at: new Date().toISOString(), revision: Number(stopped) + Number(ready),
    routing: {
      active_count: ready ? 0 : stopped ? 1 : 2, cleanup_pending: ready ? 1 : 0, extra_bytes: '1073741824',
      ...(ready ? { winner_attempt_id: 'fast' } : { leader_attempt_id: 'fast', leading_downloader_id: 'xunlei' }),
      candidates: [
        { attempt_id: 'slow', downloader_id: 'surge', node_id: 'node-a', status: stopped ? 'stopping' : 'running', received_bytes: '1073741824', total_bytes: '4294967296', primary: ready ? 0 : 1, active: 1, can_stop: !stopped, sample_time: now, speed_bps: 30000000, eta_seconds: 100 },
        { attempt_id: 'fast', downloader_id: 'xunlei', status: ready ? 'ready' : 'running', received_bytes: '2147483648', total_bytes: '4294967296', primary: ready ? 1 : 0, active: ready ? 0 : 1, can_stop: !stopped, sample_time: now, speed_bps: 100000000, eta_seconds: 20 },
      ],
    },
  });
  await page.route(/\/api\/v1\/tasks\?/, async (route) => route.fulfill({ json: { items: [routes()] } }));
  await page.route(`**${endpoint}`, async (route) => route.fulfill({ json: routes() }));
  await page.route(`**${endpoint}/routes/slow/cancel`, async (route) => {
    expect(route.request().method()).toBe('POST');
    expect(route.request().headers()['x-csrf-token']).toBeTruthy();
    stopped = true;
    await route.fulfill({ status: 202, json: routes() });
  });
  await page.goto('/login');
  await page.getByLabel('本地账号').fill('fixture-user');
  await page.getByLabel('密码').fill('fixture-user-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await expect(page.getByRole('link', { name: '下载任务', exact: true })).toBeVisible();
  await page.goto('/tasks');
  const row = page.getByRole('row').filter({ hasText: 'Browser sample.iso' });
  await expect(row.getByRole('cell', { name: /迅雷.*2 路竞速/ })).toBeVisible();
  await expect(row.getByRole('cell', { name: /50%/ })).toBeVisible();
  await expect(row.getByRole('cell', { name: /95\.37 MiB\/s/ })).toBeVisible();
  await row.getByRole('link', { name: 'Browser sample.iso' }).click();
  await expect(page.getByRole('progressbar', { name: '下载进度' })).toHaveAttribute('value', '50');
  await expect(page.locator('.task-meter')).toContainText('95.37 MiB/s');
  const panel = page.getByRole('region', { name: '下载路线' });
  await expect(panel).toContainText('迅雷 · 下载中 · 当前领先');
  await expect(panel).toContainText('2 路进行中');
  await panel.getByRole('button', { name: '停止这一路 · Surge' }).click();
  await expect(panel).toContainText('1 路进行中');
  ready = true;
  await expect(panel).toContainText('迅雷 · 已交付');
  await expect(panel).toContainText('1 路待回收');
  await expect(panel).not.toContainText('当前领先');
  await expect(panel.getByRole('button')).toHaveCount(0);
});
