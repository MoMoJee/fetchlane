import { expect, test } from '@playwright/test';

test('E03 local sign-in and E18 disabled Baidu visibility', async ({ page }) => {
  await page.goto('/tasks');
  await expect(page).toHaveURL(/\/login/);
  await page.getByLabel('本地账号').fill('fixture-user');
  await page.getByLabel('密码').fill('fixture-user-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await expect(page.getByRole('heading', { name: '下载任务', exact: true })).toBeVisible();
  await page.getByRole('link', { name: '高级下载' }).click();
  await expect(page.getByText('百度网盘 · 暂不可用')).toBeVisible();
  await page.getByLabel('来源类型').selectOption('baidu_share');
  await expect(page.getByRole('button', { name: '开始下载', exact: true })).toBeDisabled();
  await page.locator('.account-toggle').click();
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
  await page.getByRole('link', { name: '高级下载' }).click();
  await page
    .getByLabel('URL', { exact: true })
    .fill(`https://fetchlane-fixture.invalid/${test.info().project.name}/same.bin`);
  await page.getByRole('button', { name: '开始下载', exact: true }).click();
  await expect(page.getByRole('link', { name: '查看文件' })).toBeVisible({ timeout: 15_000 });
  const downloadEvent = page.waitForEvent('download');
  await page.getByRole('link', { name: '下载到本机' }).click();
  const download = await downloadEvent;
  expect(await download.failure()).toBeNull();
  expect(download.suggestedFilename()).toBe('same.bin');
  await expect(page.getByText(/浏览器下载列表/)).toBeVisible();
  const task = page.url().split('/').at(-1);
  const listed = await page.request.get('/api/v1/files');
  const data = (await listed.json()) as { items: { task_id: string; id: string; name: string }[] };
  const file = data.items.find((item) => item.task_id === task);
  expect(file?.name).toBe('same.bin');
  const part = await page.request.get(`/api/v1/files/${file?.id}/content`, {
    headers: { Range: 'bytes=0-4' },
  });
  expect(part.status()).toBe(206);
  expect(await part.text()).toBe('https');
  const session = (await (await page.request.get('/api/v1/session')).json()) as { csrf: string };
  const archive = await page.request.post('/api/v1/archives', {
    headers: {
      'X-CSRF-Token': session.csrf,
      'Idempotency-Key': `archive-${task}`,
      Origin: 'http://127.0.0.1:8091',
    },
    data: { file_ids: [file?.id] },
  });
  expect(archive.status()).toBe(202);
  const { id } = (await archive.json()) as { id: string };
  await page.goto(`/archives/${id}`);
  await expect(page.getByRole('link', { name: '下载 ZIP' })).toBeVisible({ timeout: 15_000 });
  await expect(page.getByRole('heading', { name: '包内文件' })).toBeVisible();
  await expect(page.getByText('same.bin', { exact: true })).toBeVisible();
  const zipEvent = page.waitForEvent('download');
  await page.getByRole('link', { name: '下载 ZIP' }).click();
  const zip = await zipEvent;
  expect(await zip.failure()).toBeNull();
  expect(zip.suggestedFilename()).toMatch(/\.zip$/);
  await expect(page).toHaveURL(new RegExp(`/archives/${id}$`));
  await page.goto(`/files?task_id=${task}`);
  await page.getByLabel('全选任务').check();
  const originalEvent = page.waitForEvent('download');
  await page.getByRole('button', { name: '直接下载' }).click();
  const original = await originalEvent;
  expect(original.suggestedFilename()).toBe('same.bin');
  expect(await original.failure()).toBeNull();
  const packedEvent = page.waitForEvent('download');
  await page.getByRole('button', { name: '打包下载' }).click();
  const packed = await packedEvent;
  expect(packed.suggestedFilename()).toMatch(/\.zip$/);
  expect(await packed.failure()).toBeNull();
});

test('E08 downloader schema drives selectable options and submits typed values', async ({ page }) => {
  await page.route('**/api/v1/downloaders', (route) =>
    route.fulfill({
      json: {
        items: [
          {
            id: 'xunlei',
            source_kinds: ['url'],
            protocols: ['http', 'https'],
            available: true,
            slots: 8,
            parameter_mode: 'engine_managed',
            parameters: [],
          },
          {
            id: 'aria2',
            source_kinds: ['url'],
            protocols: ['https'],
            available: true,
            slots: 2,
            parameter_mode: 'configurable',
            parameters: [
              { name: 'split', type: 'integer', label: 'Splits', minimum: 1, maximum: 16 },
              { name: 'resume', type: 'boolean', label: 'Resume' },
            ],
          },
        ],
      },
    }),
  );
  await page.goto('/login');
  await page.getByLabel('本地账号').fill('fixture-user');
  await page.getByLabel('密码').fill('fixture-user-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await page.getByRole('link', { name: '高级下载' }).click();
  await page.getByLabel('URL', { exact: true }).fill('https://fetchlane-fixture.invalid/options');
  await page.getByRole('combobox', { name: '下载器' }).selectOption('xunlei');
  await expect(page.getByLabel('分片并发数')).toHaveCount(0);
  await page.getByRole('combobox', { name: '下载器' }).selectOption('');
  await page.getByLabel('分片并发数').fill('17');
  await expect(page.getByRole('button', { name: '开始下载', exact: true })).toBeDisabled();
  await page.getByLabel('分片并发数').fill('4');
  await page.getByLabel('断点续传').selectOption('false');
  await expect(page.getByText('可用下载器 · aria2')).toBeVisible();
  await page.route('**/api/v1/tasks', (route) =>
    route.fulfill({ status: 422, json: { code: 'fixture', raw_message: 'fixture', source: 'fixture' } }),
  );
  const posted = page.waitForRequest((req) => req.method() === 'POST' && req.url().endsWith('/api/v1/tasks'));
  await page.getByRole('button', { name: '开始下载', exact: true }).click();
  expect((await posted).postDataJSON().options).toEqual({ split: 4, resume: false });
});

// These additional login flows share the real fixture server with the base suite.
// The test proxy gives each flow its own client IP without relaxing the server limit.
async function loginFromFixtureIP(page: import('@playwright/test').Page, ip: string) {
  await page.route('**/api/v1/session/local', (route) =>
    route.continue({ headers: { ...route.request().headers(), 'x-real-ip': ip } }),
  );
}

test('E03 returns to the same workspace path after session expiry', async ({ page }) => {
  await loginFromFixtureIP(page, '192.0.2.11');
  await page.goto('/login');
  await page.getByLabel('本地账号').fill('fixture-user');
  await page.getByLabel('密码').fill('fixture-user-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await expect(page.getByRole('heading', { name: '下载任务', exact: true })).toBeVisible();
  await page.route(
    '**/api/v1/files?**',
    (route) => route.fulfill({ status: 401, json: { code: 'unauthenticated' } }),
    { times: 1 },
  );
  await page.getByRole('link', { name: '我的文件', exact: true }).click();
  await expect(page).toHaveURL(/\/login\?return=%2Ffiles$/);
  await page.getByLabel('本地账号').fill('fixture-user');
  await page.getByLabel('密码').fill('fixture-user-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await expect(page).toHaveURL(/\/files$/);
  await expect(page.getByRole('heading', { name: '我的文件' })).toBeVisible();
});

test('E17 renders the full native errno and raw text as text', async ({ page }) => {
  await loginFromFixtureIP(page, '192.0.2.12');
  await page.goto('/login');
  await page.getByLabel('本地账号').fill('fixture-user');
  await page.getByLabel('密码').fill('fixture-user-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await expect(page.getByRole('heading', { name: '下载任务', exact: true })).toBeVisible();
  await page.route('**/api/v1/tasks/native-error', (route) =>
    route.fulfill({
      contentType: 'application/json',
      body: '{"id":"native-error","status":"failed","progress":0,"error":{"code":9007199254740993,"errno":-310,"http_status":402,"hitcode":102,"upstream_request_id":9223372036854776007,"raw_message":"<b>native error</b>"}}',
    }),
  );
  await page.goto('/tasks/native-error');
  const issue = page.getByRole('alert');
  await expect(issue).toContainText('9007199254740993');
  await expect(issue).toContainText('errno -310');
  await expect(issue).toContainText('HTTP 402');
  await expect(issue).toContainText('hitcode 102');
  await expect(issue).toContainText('9223372036854776007');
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
  await page.getByText('支持的链接').click();
  await expect(page.getByText('测试下载器 · 可用')).toBeVisible();
  const instant = page.getByRole('checkbox', { name: '粘贴即下载' });
  await instant.uncheck();
  const allowPaste = await page.getByLabel('下载链接', { exact: true }).evaluate((input) => {
    const event = new Event('paste', { bubbles: true, cancelable: true });
    Object.defineProperty(event, 'clipboardData', {
      value: { getData: () => 'https://fetchlane-fixture.invalid/no-submit.bin' },
    });
    return input.dispatchEvent(event);
  });
  expect(allowPaste).toBe(true);
  await page.reload();
  await expect(instant).not.toBeChecked();
  await instant.check();
  await page.getByLabel('下载链接', { exact: true }).evaluate((input, browser) => {
    const event = new Event('paste', { bubbles: true, cancelable: true });
    Object.defineProperty(event, 'clipboardData', {
      value: { getData: () => `https://fetchlane-fixture.invalid/${browser}/paste.bin` },
    });
    input.dispatchEvent(event);
  }, test.info().project.name);
  await expect(page.getByRole('link', { name: '查看进度' })).toBeVisible();
  await expect(page.getByRole('link', { name: 'paste.bin' }).first()).toBeVisible();
  for (const width of [360, 1280]) {
    await page.setViewportSize({ width, height: 800 });
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    await expect(page.getByRole('heading', { name: '下载任务', exact: true })).toBeVisible();
  }
});

test('E14 management history, storage and audit are usable at mobile width', async ({ page }) => {
  await loginFromFixtureIP(page, '192.0.2.14');
  await page.setViewportSize({ width: 390, height: 844 });
  await page.route('**/api/v1/admin/overview', async (route) => {
    const response = await route.fetch();
    const real = await response.json();
    await route.fulfill({
      response,
      json: { ...real, process: { ...real.process, cpu_usage_ns: '5300000000', rss_kib: '1572864' } },
    });
  });
  await page.route('**/api/v1/admin/history?*', async (route) => {
    const minute = 60 * Math.floor(Date.now() / 60000);
    const series = new URL(route.request().url()).searchParams.get('series');
    await route.fulfill({
      json: {
        series,
        from: minute - 3540,
        to: minute,
        items:
          series === 'host.memory_used_kib'
            ? [{ minute: minute - 60, source: 'procfs', samples: 12, mean: 1048576, peak: 1572864 }]
            : [],
      },
    });
  });
  await page.goto('/login');
  await page.getByLabel('本地账号').fill('fixture-admin');
  await page.getByLabel('密码').fill('fixture-admin-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await page.getByRole('link', { name: '管理', exact: true }).click();
  await expect(page.getByRole('heading', { name: '资源趋势' })).toHaveCount(0);
  await page.getByText('资源趋势与系统诊断').click();
  await expect(page.getByRole('heading', { name: '资源趋势' })).toBeVisible();
  await expect(page.getByRole('combobox', { name: '窗口' })).toHaveValue('1h');
  await expect(page.getByText('CPU 累计耗时')).toBeVisible();
  await expect(page.getByText('5.3 秒')).toBeVisible();
  await expect(page.getByText('1.5 GiB', { exact: true })).toBeVisible();
  await page.getByRole('combobox', { name: '指标' }).selectOption('host.memory_used_kib');
  await expect(page.getByRole('img', { name: '内存用量趋势，横轴为采样时间，纵轴为内存用量' })).toBeVisible();
  await expect(page.getByText(/最近分钟平均 1 GiB · 区间最高 1.5 GiB/)).toBeVisible();
  await page.getByRole('link', { name: '存储', exact: true }).click();
  await expect(page.getByRole('heading', { name: '应用账本' })).toBeVisible();
  await expect(page.getByRole('link', { name: '存储', exact: true })).toHaveAttribute('aria-current', 'page');
  await page.getByRole('link', { name: '审计', exact: true }).click();
  await expect(page.getByRole('heading', { name: '审计记录' })).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
});

test('controls follow actual task states and downloader capabilities', async ({ page }) => {
  await loginFromFixtureIP(page, '192.0.2.21');
  await page.goto('/login');
  await page.getByLabel('本地账号').fill('fixture-user');
  await page.getByLabel('密码').fill('fixture-user-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await expect(page.getByRole('heading', { name: '下载任务', exact: true })).toBeVisible();
  await expect(page.getByRole('link', { name: '管理', exact: true })).toHaveCount(0);
  await expect(page.getByRole('button', { name: '上传 BT 种子' })).toHaveCount(0);
  await page.getByRole('button', { name: '失败', exact: true }).click();
  await page.reload();
  await expect(page.getByRole('button', { name: '失败', exact: true })).toHaveAttribute(
    'aria-pressed',
    'true',
  );
  const states = [
    ['running', 'PHASE_TYPE_PAUSED', '', '取消下载'],
    ['cancel_requested', '', 'failover_stopping', '取消下载'],
    ['cancel_requested', '', '', ''],
    ['failed', '', '', '重试'],
    ['cancelled', '', '', '重试'],
    ['ready', '', '', ''],
  ];
  for (const [status, native_state, queue_reason, action] of states) {
    await page.route(
      '**/api/v1/tasks/check',
      (route) =>
        route.fulfill({
          json: { id: 'check', title: 'example.bin', status, native_state, queue_reason, progress: 0 },
        }),
      { times: 1 },
    );
    await page.goto('/tasks/check');
    await expect(page.getByRole('heading', { name: 'example.bin' })).toBeVisible();
    await expect(page.getByRole('button', { name: /暂停|恢复|继续下载/ })).toHaveCount(0);
    await expect(page.getByText('PHASE_TYPE_PAUSED', { exact: false })).toHaveCount(0);
    if (action) await expect(page.getByRole('button', { name: action })).toBeEnabled();
    await expect(page.locator('main button')).toHaveCount(action ? 1 : 0);
    if (native_state) await expect(page.getByText('已暂停')).toBeVisible();
  }
  await page.goto('/admin');
  await expect(page.getByRole('alert')).toContainText('需要管理员权限');
  await expect(page.getByRole('navigation', { name: '管理区' })).toHaveCount(0);
});

test('generated ZIP is not selectable, and deletion names the file', async ({ page }) => {
  await loginFromFixtureIP(page, '192.0.2.22');
  await page.setViewportSize({ width: 320, height: 800 });
  const common = {
    task_id: 'task',
    bytes: '4096',
    expires_at: '2030-01-01T00:00:00Z',
    sha256: 'f'.repeat(64),
  };
  await page.route('**/api/v1/files?**', (route) =>
    route.fulfill({
      json: {
        items: [
          { ...common, id: 'a', is_archive: true, name: 'generated.zip' },
          { ...common, id: 'c', is_archive: false, in_active_archive: true, name: 'busy.pdf' },
          { ...common, id: 'b', is_archive: false, name: 'original.zip', task_title: 'trip.zip' },
        ],
      },
    }),
  );
  await page.route('**/api/v1/archives', (route) => route.fulfill({ json: { items: [] } }));
  await page.goto('/login?return=/files');
  await page.getByLabel('本地账号').fill('fixture-user');
  await page.getByLabel('密码').fill('fixture-user-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await expect(page.getByRole('checkbox')).toHaveCount(4);
  await page.getByText(/已打包的 ZIP/).click();
  await expect(page.getByRole('checkbox', { name: '选择 generated.zip' })).toHaveCount(0);
  const busy = page.getByRole('listitem').filter({ hasText: 'busy.pdf' });
  await expect(busy).toContainText('正在打包');
  await expect(busy.getByRole('button', { name: '删除' })).toHaveCount(0);
  await page.getByRole('checkbox', { name: '选择 original.zip' }).check();
  await expect(page.getByRole('button', { name: '打包下载' })).toBeEnabled();
  const row = page.getByRole('listitem').filter({ hasText: 'original.zip' });
  await page.getByRole('link', { name: '查看任务', exact: true }).click();
  await page.goBack();
  await expect(page.getByRole('checkbox', { name: '选择 original.zip' })).toBeChecked();
  await row.getByText('文件信息').click();
  await expect(row).toContainText(common.sha256);
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(320);
  await row.getByRole('button', { name: '删除' }).click();
  await expect(page.getByRole('dialog')).toContainText('original.zip');
  await page.keyboard.press('Escape');
  await expect(page.getByRole('dialog')).toHaveCount(0);
});

test('overview plots measured data, preserves gaps and links to the matching queue', async ({ page }) => {
  await loginFromFixtureIP(page, '192.0.2.23');
  await page.route('**/api/v1/admin/overview', async (route) => {
    const res = await route.fetch();
    const actual = await res.json();
    await route.fulfill({
      response: res,
      json: {
        ...actual,
        queue: { running: 5, queued: 3, failed: 2 },
        activity: { downloading: 4, sampled: 3, bytes_per_second: 3145728 },
        traffic: { retrieved_bytes_per_second: 0 },
        downloader_activity: { fixture: { downloading: 4, sampled: 3, bytes_per_second: 3145728 } },
        top_users: [{ id: 'sample', name: '存储样例', used_bytes: '1048576', quota_bytes: '2097152' }],
        host: {
          cpu_percent: 0,
          memory_used_kib: 1048576,
          MemTotal_kib: 2097152,
          receive_bytes_per_second: 1048576,
          send_bytes_per_second: 0,
          field_status: { send_bytes_per_second: 'stale' },
        },
      },
    });
  });
  await page.route('**/api/v1/admin/history?*', (route) =>
    route.fulfill({
      json: {
        from: 60,
        to: 360,
        items: [60, 120, 300, 360].map((minute, i) => ({
          minute,
          mean: i * 10,
          peak: i * 15,
          source: 'procfs',
          samples: 12,
        })),
      },
    }),
  );
  await page.goto('/login?return=/admin');
  await page.getByLabel('本地账号').fill('fixture-admin');
  await page.getByLabel('密码').fill('fixture-admin-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  const operations = page.locator('.operations-dashboard');
  await expect(operations.getByText('下载总速')).toBeVisible();
  await expect(operations.getByText('3 MiB/s', { exact: true }).first()).toBeVisible();
  await expect(operations.getByText('0 B/s', { exact: true })).toBeVisible();
  await expect(operations.getByText('已采集 3 / 4 项').first()).toBeVisible();
  await expect(operations.getByRole('link', { name: '存储样例' })).toBeVisible();
  await expect(operations.locator('.dashboard')).toHaveCount(0);
  await operations.getByText('资源趋势与系统诊断').click();
  const dashboard = page.locator('.dashboard');
  await expect(dashboard).toContainText('0%');
  await expect(dashboard).toContainText('1 GiB / 2 GiB');
  await expect(dashboard).toContainText('过期');
  await expect(dashboard.getByRole('progressbar', { name: '下行' })).toHaveAttribute('value', '1048576');
  await expect(dashboard.getByRole('progressbar', { name: '上行' })).toHaveCount(0);
  await page.getByText('查看采样数据').click();
  const samples = page.getByRole('table').filter({ hasText: '样本数' });
  await expect(samples.getByRole('row')).toHaveCount(5);
  await expect(samples).toContainText('45%');
  for (const width of [320, 768, 1280]) {
    await page.setViewportSize({ width, height: 900 });
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
  }
  await dashboard.getByRole('link', { name: /运行/ }).click();
  await expect(page.getByLabel('任务状态')).toHaveValue('active');
});

test('administrator verifies and reconnects a downloader account on mobile', async ({ page }) => {
  await loginFromFixtureIP(page, '192.0.2.22');
  await page.setViewportSize({ width: 390, height: 844 });
  let verified = false;
  let operations = 0;
  await page.route('**/api/v1/admin/downloaders/xunlei/account', async (route) => {
    await route.fulfill({
      json: verified
        ? { status: 'authorized', masked_identity: '例•••', membership: 'platinum', actions: ['reconnect'] }
        : { status: 'unavailable', actions: ['reconnect'] },
    });
  });
  await page.route('**/api/v1/admin/downloaders/xunlei/account/actions', async (route) => {
    expect(route.request().method()).toBe('POST');
    expect(route.request().headers()['x-csrf-token']).toBeTruthy();
    expect(route.request().postDataJSON()).toEqual({ action: 'reconnect' });
    operations++;
    verified = operations === 2;
    await route.fulfill({ status: verified ? 204 : 502 });
  });
  await page.goto('/login');
  await page.getByLabel('本地账号').fill('fixture-admin');
  await page.getByLabel('密码').fill('fixture-admin-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await page.getByRole('link', { name: '管理', exact: true }).click();
  await page.getByRole('link', { name: '下载器', exact: true }).click();
  const thunder = page.getByRole('region', { name: '迅雷后台账号' });
  await expect(thunder.getByText('暂时无法查询', { exact: true })).toBeVisible();
  await thunder.getByRole('button', { name: '重新连接' }).click();
  await expect(thunder.getByRole('alert')).toHaveText('重新连接失败。请重试。');
  await thunder.getByRole('button', { name: '重新连接' }).click();
  await expect(thunder.getByText('已授权', { exact: true })).toBeVisible();
  await expect(thunder.getByText('例•••')).toBeVisible();
  await expect(thunder.getByText('白金会员')).toBeVisible();
  const baidu = page.getByRole('region', { name: '百度网盘后台账号' });
  await expect(baidu.getByText('未配置')).toBeVisible();
  await expect(baidu.getByRole('button')).toHaveCount(0);
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
});

test('batch preserves rejected lines and retries without resubmitting successes', async ({ page }) => {
  await loginFromFixtureIP(page, '192.0.2.29');
  await page.setViewportSize({ width: 390, height: 844 });
  const seen: { url: string; key: string; code?: string }[] = [];
  const name = `batch-ui-${test.info().project.name}.bin`;
  const fixtureURL = `https://fetchlane-fixture.invalid/${name}?signature=example`;
  const share = 'https://pan.baidu.com/s/example?pwd=Ab12';
  await page.route('**/api/v1/downloaders', async (route) => {
    const response = await route.fetch();
    const { items } = await response.json();
    await route.fulfill({
      response,
      json: {
        items: items.map((item: { id: string }) =>
          item.id === 'baidu'
            ? {
                ...item,
                available: true,
                source_kinds: ['baidu_share'],
                protocols: ['baidu_share'],
                parameters: [],
              }
            : item,
        ),
      },
    });
  });
  let firstShare = true;
  await page.route('**/api/v1/tasks', async (route) => {
    if (route.request().method() !== 'POST') {
      await route.continue();
      return;
    }
    const source = route.request().postDataJSON().source;
    seen.push({
      url: source.url,
      key: route.request().headers()['idempotency-key'],
      code: source.extraction_code,
    });
    if (source.url === share && firstShare) {
      firstShare = false;
      await route.fulfill({ status: 502, json: { code: 'fixture_error' } });
      return;
    }
    if (source.url === share) {
      await route.fulfill({
        status: 202,
        json: {
          id: 'mock-baidu',
          status: 'queued',
          progress: 0,
          created_at: new Date().toISOString(),
          revision: 1,
          title: '示例',
        },
      });
      return;
    }
    await route.continue();
  });
  await page.goto('/login');
  await page.getByLabel('本地账号').fill('fixture-user');
  await page.getByLabel('密码').fill('fixture-user-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  const box = page.getByLabel('下载链接', { exact: true });
  await box.fill(fixtureURL + '\n\n链接：' + share + '\n提取码：Ab12\n无效行');
  await page.getByRole('button', { name: '开始下载', exact: true }).click();
  await expect(page.getByText('2 条未提交，已保留在输入框')).toBeVisible();
  await expect(box).toHaveValue('链接：' + share + ' 提取码：Ab12\n无效行');
  await expect(page.getByRole('table', { name: '下载记录' })).not.toContainText('signature=example');
  await page.getByRole('button', { name: '开始下载', exact: true }).click();
  await expect(page.getByText('1 条未提交，已保留在输入框')).toBeVisible();
  await expect(box).toHaveValue('无效行');
  expect(seen.map((item) => item.url)).toEqual([fixtureURL, share, share]);
  expect(seen[1].key).toEqual(seen[2].key);
  expect(seen[1].code).toBe('Ab12');
  await page.getByRole('table', { name: '下载记录' }).getByRole('link', { name, exact: true }).click();
  await expect(page.getByText(fixtureURL, { exact: true })).toBeVisible();
  await expect(page.getByRole('button', { name: '复制', exact: true })).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
});

test('E13 task selection spans pages, downloads originals and automatically retrieves the finished ZIP', async ({ page }) => {
  await loginFromFixtureIP(page, '192.0.2.35');
  const file = { task_id: 'task-a', task_title: '旅行影像', bytes: '4096', expires_at: '2030-01-01T00:00:00Z', is_archive: false, sha256: '' };
  await page.route('**/api/v1/files?**', (route) => route.fulfill({ json:
    new URL(route.request().url()).searchParams.get('cursor')
      ? { items: [{ ...file, id: 'c', name: '海边.jpg' }] }
      : { items: [{ ...file, id: 'a', name: '日落.mp4' }, { ...file, id: 'b', name: '路线.pdf', task_id: 'task-b', task_title: '行程资料' }], next_cursor: 'next' },
  }));
  let posted: string[] = [];
  await page.route('**/api/v1/archives', (route) => {
    if (route.request().method() === 'GET') return route.fulfill({ json: { items: [] } });
    posted = route.request().postDataJSON().file_ids;
    return route.fulfill({ status: 202, json: { id: 'test-zip' } });
  });
  let stage = 'running';
  await page.route('**/api/v1/archives/test-zip', (route) => route.fulfill({ json: {
    id: 'test-zip', file_count: 2, created_at: '2026-12-14T00:00:00Z',
    status: stage === 'ready' ? 'ready' : 'running', file_id: stage === 'ready' ? 'zip' : undefined,
    progress: { processed_bytes: stage === 'running' ? '4096' : '8192', total_bytes: '8192', completed_files: stage === 'running' ? 1 : 2, saving: stage === 'saving' },
  } }));
  const downloads: string[] = [];
  page.on('download', (download) => downloads.push(download.url().split('/').at(-2)!));
  await page.route('**/api/v1/files/*/content', (route) => route.fulfill({
    headers: { 'Content-Disposition': `attachment; filename=${route.request().url().split('/').at(-2)}.bin` }, body: 'fixture',
  }));
  await page.goto('/login?return=/files');
  await page.getByLabel('本地账号').fill('fixture-user');
  await page.getByLabel('密码').fill('fixture-user-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await expect(page.getByText('2 个任务 · 3 个文件')).toBeVisible();
  const search = page.getByLabel('搜索任务或文件');
  await search.fill('海边');
  await expect(page.getByText('1 个任务 · 2 个文件')).toBeVisible();
  await page.getByLabel('选择任务 旅行影像').check();
  await expect(page.getByLabel('选择 日落.mp4')).toBeChecked();
  await search.clear();
  await expect(page.getByLabel('选择任务 行程资料')).not.toBeChecked();
  const all = page.getByLabel('全选任务');
  await all.check();
  await page.getByRole('button', { name: /旅行影像/ }).click();
  await page.getByLabel('选择 海边.jpg').uncheck();
  await expect(page.getByLabel('选择任务 旅行影像')).toHaveJSProperty('indeterminate', true);
  await expect(all).toHaveJSProperty('indeterminate', true);
  await page.getByRole('button', { name: '直接下载' }).click();
  await expect.poll(() => downloads.slice().sort()).toEqual(['a', 'b']);
  await page.getByRole('button', { name: '打包下载' }).click();
  await expect(page.getByRole('progressbar', { name: '打包进度' })).toHaveAttribute('value', '50');
  expect(posted.sort()).toEqual(['a', 'b']);
  stage = 'saving';
  await expect(page.getByText('正在保存 ZIP')).toBeVisible();
  stage = 'ready';
  await expect.poll(() => downloads).toContain('zip');
  await expect(page.getByRole('link', { name: '下载 ZIP' })).toBeVisible();
  await page.reload();
  await expect(page.getByRole('link', { name: '下载 ZIP' })).toBeVisible();
  expect(downloads).toHaveLength(3);
});

test('E04 personal token defaults, optional permissions and read-only metadata', async ({ page, request }) => {
  await loginFromFixtureIP(page, '192.0.2.41');
  await page.goto('/login');
  await page.getByLabel('本地账号').fill('fixture-user');
  await page.getByLabel('密码').fill('fixture-user-password');
  await page.getByRole('button', { name: '使用本地账号登录' }).click();
  await page.getByRole('button', { name: /账号菜单/ }).click();
  await page.getByRole('link', { name: '我的 API Token' }).click();
  const boxes = page.getByRole('checkbox');
  await expect(boxes).toHaveCount(7);
  await expect(page.getByRole('checkbox', { checked: true })).toHaveCount(7);
  const label = `personal-${test.info().project.name}`;
  await page.getByLabel('用途').fill(label);
  const issue = page.getByRole('button', { name: '签发' });
  await issue.click();
  const token = await page.getByLabel('Token 明文').inputValue();
  const headers = { Authorization: `Bearer ${token}` };
  const response = await request.get('/api/v1/tokens', { headers });
  expect(response.status()).toBe(200);
  const { items } = await response.json();
  expect(items).toContainEqual(expect.objectContaining({
    label, scopes: ['submit', 'read', 'archives', 'cancel', 'delete', 'source:read', 'tokens:read'],
  }));
  await page.getByRole('button', { name: '关闭' }).click();
  await page.getByLabel('查看与取回').uncheck();
  const source = page.getByLabel('查看原始来源');
  await expect(source).toBeDisabled();
  await expect(source).not.toBeChecked();
  for (const box of await boxes.all()) if (await box.isChecked()) await box.uncheck();
  await expect(issue).toBeDisabled();
  await page.getByLabel('查看我的 Token 列表').check();
  await expect(issue).toBeEnabled();
  await page.getByRole('listitem').filter({ hasText: label }).getByRole('button', { name: '撤销' }).click();
  await expect(page.getByRole('listitem').filter({ hasText: label })).toContainText('已撤销');
});
