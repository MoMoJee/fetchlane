import { expect, test } from '@playwright/test';

test('E02 boots the compiled UI and keeps API failures in JSON', async ({ page, request }) => {
  await page.goto('/login');
  await expect(page.getByRole('heading', { name: '登录荟下载' })).toBeVisible();
  await page.getByText('关于荟下载').click();
  await expect(page.getByRole('status')).toContainText('版本');
  await page.reload();
  await expect(page.getByRole('heading', { name: '登录荟下载' })).toBeVisible();
  const response = await request.get('/api/v1/missing');
  expect(response.status()).toBe(404);
  expect((await response.json()).code).toBe('route_not_found');
});
