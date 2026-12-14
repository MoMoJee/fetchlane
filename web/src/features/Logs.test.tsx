import { cleanup, render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, expect, test } from 'vitest';
import { Savings, TaskLog } from './Logs';

const baiduTask = {
  id: 'fixture',
  title: '百度分享样本',
  created_at: '2026-12-13T00:00:00Z',
  status: 'running',
  downloader_id: 'baidu',
  progress: 0,
  received_bytes: '0',
  total_bytes: '67108864',
} as const;

afterEach(cleanup);

test('the Baidu task shows actual receive speed before any interval is verified', () => {
  const { rerender } = render(
    <MemoryRouter>
      <TaskLog
        items={[{ ...baiduTask, native_state: 'downloading', speed_source: 'baidu_range_stream', speed_bps: 1048576 }]}
      />
    </MemoryRouter>,
  );
  expect(screen.getByText('下载中')).toBeTruthy();
  expect(screen.getByText('0%')).toBeTruthy();
  expect(screen.getByText(/\/s 接收$/)).toBeTruthy();
  rerender(
    <MemoryRouter>
      <TaskLog items={[{ ...baiduTask, status: 'finalizing', progress: 100 }]} />
    </MemoryRouter>,
  );
  expect(screen.getByText('正在保存文件')).toBeTruthy();
});

test('savings distinguishes a valid zero from an unavailable baseline', () => {
  const { container, rerender } = render(<Savings detail />);
  expect(container.textContent).toBe('');
  const value = {
    backend: 'aria2',
    method: 'standard',
    actual_ms: 15000,
    baseline_ms: 10000,
    saved_ms: 0,
    bytes: 300000000,
    version: 1,
  } as const;
  rerender(<Savings value={value} />);
  expect(container.textContent).toBe('大约为您节省了 0 秒');
  rerender(<Savings value={{ ...value, method: 'zero_rate', baseline_ms: 86400000, saved_ms: 86385000 }} detail />);
  expect(container.textContent).toContain('23 小时 59 分 45 秒');
  expect(container.textContent).toContain('30 秒无数据');
});
