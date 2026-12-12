import { expect, test } from '@playwright/test';

test('E03 local sign-in and E18 disabled Baidu visibility', async ({ page }) => {
  await page.goto('/tasks');
  await expect(page).toHaveURL(/\/login/);
  await page.getByLabel('本地账号').fill('fixture-user');
  await page.getByLabel('密码').fill('fixture-user-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await expect(page.getByRole('heading', { name: '下载任务' })).toBeVisible();
  await page.getByRole('link', { name: '手选与参数' }).click();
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


test('E05/E07/E13 browser download, native Range, and archive', async ({ page }) => {
  await page.goto('/login');
  await page.getByLabel('本地账号').fill('fixture-user');
  await page.getByLabel('密码').fill('fixture-user-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await page.getByRole('link', { name: '手选与参数' }).click();
  await page.getByLabel('URL', { exact: true }).fill(`https://fetchlane-fixture.invalid/${test.info().project.name}/same.bin`);
  await page.getByRole('button', { name: '提交', exact: true }).click();
  await expect(page.getByRole('link', { name: '查看成品' })).toBeVisible({ timeout: 15_000 });
  const task = page.url().split('/').at(-1);
  const listed = await page.request.get('/api/v1/files');
  const data = await listed.json() as { items: { task_id: string; id: string; name: string }[] };
  const file = data.items.find(item => item.task_id === task);
  expect(file?.name).toBe('same.bin');
  const part = await page.request.get(`/api/v1/files/${file?.id}/content`, { headers: { Range: 'bytes=0-4' } });
  expect(part.status()).toBe(206);
  expect(await part.text()).toBe('https');
  const session = await (await page.request.get('/api/v1/session')).json() as { csrf: string };
  const archive = await page.request.post('/api/v1/archives', { headers: { 'X-CSRF-Token': session.csrf, 'Idempotency-Key': `archive-${task}`, Origin: 'http://127.0.0.1:8091' }, data: { file_ids: [file?.id] } });
  expect(archive.status()).toBe(202);
  const { id } = await archive.json() as { id: string };
  await page.goto(`/archives/${id}`);
  await expect(page.getByRole('link', { name: '取回 ZIP' })).toBeVisible({ timeout: 15_000 });
});


test('E08 downloader schema drives selectable options and submits typed values', async ({ page }) => {
  await page.route('**/api/v1/downloaders', route => route.fulfill({ json: { items: [
    { id: 'xunlei', source_kinds: ['url'], protocols: ['http','https'], available: true, slots: 8, parameter_mode: 'engine_managed', parameters: [] },
    { id: 'aria2', source_kinds: ['url'], protocols: ['https'], available: true, slots: 2, parameter_mode: 'configurable', parameters: [
      { name: 'split', type: 'integer', label: 'Splits', minimum: 1, maximum: 16 },
      { name: 'resume', type: 'boolean', label: 'Resume' },
    ] },
  ] } }));
  await page.goto('/login');
  await page.getByLabel('本地账号').fill('fixture-user');
  await page.getByLabel('密码').fill('fixture-user-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await page.getByRole('link', { name: '手选与参数' }).click();
  await page.getByLabel('URL', { exact: true }).fill('https://fetchlane-fixture.invalid/options');
  await page.getByRole('combobox', { name: '下载器' }).selectOption('xunlei');
  await expect(page.getByLabel('分片并发数')).toHaveCount(0);
  await page.getByRole('combobox', { name: '下载器' }).selectOption('');
  await page.getByLabel('分片并发数').fill('17');
  await expect(page.getByRole('button', { name: '提交', exact: true })).toBeDisabled();
  await page.getByLabel('分片并发数').fill('4');
  await page.getByLabel('断点续传').selectOption('false');
  await expect(page.getByText('符合参数的下载器：aria2')).toBeVisible();
  await page.route('**/api/v1/tasks', route => route.fulfill({ status: 422, json: { code: 'fixture', raw_message: 'fixture', source: 'fixture' } }));
  const posted = page.waitForRequest(req => req.method() === 'POST' && req.url().endsWith('/api/v1/tasks'));
  await page.getByRole('button', { name: '提交', exact: true }).click();
  expect((await posted).postDataJSON().options).toEqual({ split: 4, resume: false });
});

// These additional login flows share the real fixture server with the base suite.
// The test proxy gives each flow its own client IP without relaxing the server limit.
async function loginFromFixtureIP(page: import('@playwright/test').Page, ip: string) {
  await page.route('**/api/v1/session/local', route => route.continue({ headers: { ...route.request().headers(), 'x-real-ip': ip } }));
}

test('E03 returns to the same workspace path after session expiry', async ({ page }) => {
  await loginFromFixtureIP(page, '192.0.2.11');
  await page.goto('/login');
  await page.getByLabel('本地账号').fill('fixture-user');
  await page.getByLabel('密码').fill('fixture-user-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await expect(page.getByRole('heading', { name: '下载任务' })).toBeVisible();
  await page.route('**/api/v1/files?**', route => route.fulfill({ status: 401, json: { code: 'unauthenticated' } }), { times: 1 });
  await page.getByRole('link', { name: '成品', exact: true }).click();
  await expect(page).toHaveURL(/\/login\?return=%2Ffiles$/);
  await page.getByLabel('本地账号').fill('fixture-user');
  await page.getByLabel('密码').fill('fixture-user-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await expect(page).toHaveURL(/\/files$/);
  await expect(page.getByRole('heading', { name: '成品' })).toBeVisible();
});

test('E17 renders the full native errno and raw text as text', async ({ page }) => {
  await loginFromFixtureIP(page, '192.0.2.12');
  await page.goto('/login');
  await page.getByLabel('本地账号').fill('fixture-user');
  await page.getByLabel('密码').fill('fixture-user-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await expect(page.getByRole('heading', { name: '下载任务' })).toBeVisible();
  await page.route('**/api/v1/tasks/native-error', route => route.fulfill({ contentType: 'application/json', body: '{"id":"native-error","status":"failed","progress":0,"error":{"code":9007199254740993,"errno":-310,"http_status":402,"raw_message":"<b>native error</b>"}}' }));
  await page.goto('/tasks/native-error');
  const issue = page.getByRole('alert');
  await expect(issue).toContainText('9007199254740993');
  await expect(issue).toContainText('errno -310');
  await expect(issue).toContainText('HTTP 402');
  await expect(issue).toContainText('<b>native error</b>');
  await expect(issue.locator('b')).toHaveCount(0);
});

test('E05 desktop and mobile paste creates a task without a second action', async ({ page }) => {
  await loginFromFixtureIP(page, '192.0.2.13');
  await page.setViewportSize({ width: 360, height: 800 });
  await page.goto('/login');
  await page.getByLabel('本地账号').fill('fixture-user');
  await page.getByLabel('密码').fill('fixture-user-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await expect(page.getByText('测试下载器 · 可用')).toBeVisible();
  await page.getByLabel('下载链接', {exact:true}).evaluate((input, browser) => {
    const event = new Event('paste', {bubbles:true,cancelable:true});
    Object.defineProperty(event, 'clipboardData', {value:{getData:() => `https://fetchlane-fixture.invalid/${browser}/paste.bin`}});
    input.dispatchEvent(event);
  }, test.info().project.name);
  await expect(page.getByRole('link', {name:'查看进度'})).toBeVisible();
  await expect(page.getByRole('link', {name:'paste.bin'}).first()).toBeVisible();
  for (const width of [360, 1280]) {
    await page.setViewportSize({width, height:800});
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    await expect(page.getByRole('heading', {name:'下载任务'})).toBeVisible();
  }
});

test('E14 management history, storage and audit are usable at mobile width', async ({ page }) => {
  await loginFromFixtureIP(page, '192.0.2.14');
  await page.setViewportSize({ width:390, height:844 });
  await page.route('**/api/v1/admin/overview', async route => {
    const response = await route.fetch();
    const real = await response.json();
    await route.fulfill({response,json:{...real,process:{...real.process,cpu_usage_ns:'5300000000',rss_kib:'1572864'}}});
  });
  await page.route('**/api/v1/admin/history?*', async route => {
    const minute = 60 * Math.floor(Date.now()/60000);
    const series = new URL(route.request().url()).searchParams.get('series');
    await route.fulfill({json:{series,from:minute-3540,to:minute,items:series==='host.memory_used_kib'?
      [{minute:minute-60,source:'procfs',samples:12,mean:1048576,peak:1572864}]:[]}});
  });
  await page.goto('/login');
  await page.getByLabel('本地账号').fill('fixture-admin');
  await page.getByLabel('密码').fill('fixture-admin-password');
  await page.getByRole('button', {name:'使用本地账号登录'}).click();
  await page.getByRole('link', {name:'管理',exact:true}).click();
  await expect(page.getByRole('heading', {name:'资源趋势'})).toBeVisible();
  await expect(page.getByRole('combobox', {name:'窗口'})).toHaveValue('1h');
  await expect(page.getByText('CPU 累计耗时')).toBeVisible();
  await expect(page.getByText('5.3 秒')).toBeVisible();
  await expect(page.getByText('1.5 GiB', {exact:true})).toBeVisible();
  await page.getByRole('combobox', {name:'指标'}).selectOption('host.memory_used_kib');
  await expect(page.getByRole('img', {name:'内存用量趋势，横轴为采样时间，纵轴为内存用量'})).toBeVisible();
  await expect(page.getByText(/最近分钟平均 1 GiB · 区间最高 1.5 GiB/)).toBeVisible();
  await page.getByRole('link', {name:'存储',exact:true}).click();
  await expect(page.getByRole('heading', {name:'应用账本'})).toBeVisible();
  await expect(page.getByRole('link', {name:'存储',exact:true})).toHaveAttribute('aria-current','page');
  await page.getByRole('link', {name:'审计',exact:true}).click();
  await expect(page.getByRole('heading', {name:'审计记录'})).toBeVisible();
  expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
});
