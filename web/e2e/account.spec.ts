import { expect, test } from '@playwright/test';

test('E03 local sign-in and E18 disabled Baidu visibility', async ({ page }) => {
  await page.goto('/tasks');
  await expect(page).toHaveURL(/\/login/);
  await page.getByLabel('本地账号').fill('fixture-user');
  await page.getByLabel('密码').fill('fixture-user-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await expect(page.getByRole('heading', { name: '下载任务' })).toBeVisible();
  await page.getByRole('link', { name: '提交下载' }).click();
  await expect(page.getByText('百度网盘 · 暂不可用')).toBeVisible();
  await page.getByLabel('来源类型').selectOption('baidu_share');
  await expect(page.getByRole('button', { name: '提交', exact: true })).toBeDisabled();
  await page.getByRole('button', { name: '退出登录' }).click();
  await expect(page).toHaveURL(/\/login/);
});

test('E04 administrator issues and revokes a token', async ({ page, request }) => {
  await page.goto('/login');
  await page.getByLabel('本地账号').fill('fixture-admin');
  await page.getByLabel('密码').fill('fixture-admin-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await page.getByRole('link', { name: '管理', exact: true }).click();
  await page.getByRole('link', { name: '用户', exact: true }).click();
  await page.getByRole('link', { name: 'fixture-user', exact: true }).click();
  const label = `browser-test-${test.info().project.name}`;
  await page.getByLabel('用途').fill(label);
  await page.getByRole('button', { name: '签发' }).click();
  const dialog = page.getByRole('region', { name: '一次性 Token' });
  await expect(dialog).toBeVisible();
  const token = await dialog.getByLabel('Token 明文').inputValue();
  await page.getByRole('button', { name: '关闭' }).click();
  await expect(dialog).toHaveCount(0);
  const headers = { Authorization: `Bearer ${token}` };
  expect((await request.get('/api/v1/downloaders', { headers })).status()).toBe(200);
  await page.getByRole('listitem').filter({ hasText: label }).getByRole('button', { name: '撤销' }).click();
  await expect(page.getByRole('listitem').filter({ hasText: label })).toContainText('已撤销');
  expect((await request.get('/api/v1/downloaders', { headers })).status()).toBe(401);
});
