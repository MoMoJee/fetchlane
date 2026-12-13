import { cleanup, render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, expect, test } from 'vitest';
import { TaskLog } from './Logs';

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
      <TaskLog items={[{ ...baiduTask, native_state: 'downloading', speed_source: 'baidu_range_stream', speed_bps: 1048576 }]} />
    </MemoryRouter>,
  );
  expect(screen.getByText('接收正文')).toBeTruthy();
  expect(screen.getByText('0%')).toBeTruthy();
  expect(screen.getByText(/\/s 接收$/)).toBeTruthy();
  rerender(
    <MemoryRouter>
      <TaskLog items={[{ ...baiduTask, status: 'finalizing', progress: 100 }]} />
    </MemoryRouter>,
  );
  expect(screen.getByText('发布到持久存储')).toBeTruthy();
});
