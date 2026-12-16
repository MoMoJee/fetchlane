import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, expect, test, vi } from 'vitest';
import { App } from './App';
import { Workspace } from '../features/Workspace';

afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

function renderPage(path: string) {
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
    <MemoryRouter initialEntries={[path]}><App /></MemoryRouter>
  </QueryClientProvider>);
}

test('E02 displays the server build on the login route', async () => {
  vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ version: 'fixture', commit: 'test' }))));
  renderPage('/login');
  expect(screen.getByRole('heading', { name: '登录荟下载' })).toBeTruthy();
  expect(await screen.findByText('版本 fixture')).toBeTruthy();
});

test('E02 handles unknown routes', () => {
  renderPage('/unknown');
  expect(screen.getByRole('heading', { name: '页面未找到' })).toBeTruthy();
});

test('admin sees the cancelling primary and race even when Surge is unavailable', async () => {
  const slots = [
    { owner_name: '甲', owner_id: 'a', task_id: 'task-a', state: 'cancel_requested', race: false },
    { owner_name: '乙', owner_id: 'b', task_id: 'task-b', state: 'stopping', race: true },
  ];
  vi.stubGlobal('fetch', vi.fn(async (url: string) => Response.json(url.endsWith('/overview')
    ? { downloaders: [{ id: 'surge', running: 2, slots: 10, available: false, slot_occupants: slots }] }
    : { nodes: [] })));
  render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter initialEntries={['/admin/downloaders']}>
        <Workspace session={{ user: { id: 'admin', display_name: '管理员', role: 'admin' }, oidc: false, csrf: '' }} />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  expect(await screen.findByRole('table', { name: 'Surge 槽位明细' })).toBeTruthy();
  expect(screen.getAllByText('取消中')).toHaveLength(2);
  expect(screen.getByText('竞速')).toBeTruthy();
  expect(screen.getByText('主路')).toBeTruthy();
  expect(screen.getByText('甲').getAttribute('href')).toBe('/admin/users/a');
  expect(screen.getByText('task-b').getAttribute('href')).toBe('/admin/tasks/task-b');
});
