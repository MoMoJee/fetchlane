import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router';
import { afterEach, expect, test, vi } from 'vitest';
import { App } from './App';

afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

function renderPage(path: string) {
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
    <MemoryRouter initialEntries={[path]}><App /></MemoryRouter>
  </QueryClientProvider>);
}

test('E02 displays the server build on the login route', async () => {
  vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ version: 'fixture', commit: 'test' }))));
  renderPage('/login');
  expect(screen.getByRole('heading', { name: '登录 FetchLane' })).toBeTruthy();
  expect(await screen.findByText('版本 fixture')).toBeTruthy();
});

test('E02 handles unknown routes', () => {
  renderPage('/unknown');
  expect(screen.getByRole('heading', { name: '页面未找到' })).toBeTruthy();
});
