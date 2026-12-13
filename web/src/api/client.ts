import { isLosslessNumber, parse } from 'lossless-json';
import type { components } from './generated';

export type Session = components['schemas']['Session'];
export type Issue = { code?: unknown; errno?: unknown; http_status?: unknown; hitcode?: unknown; upstream_request_id?: unknown; raw_message?: string; source?: string };

export class ApiError extends Error {
  constructor(readonly status: number, readonly issue: Issue) {
    super(issue.raw_message || `HTTP ${status}`);
  }
}

export const sessionExpiredEvent = 'fetchlane:session-expired';

export async function api<T>(path: string, options: RequestInit = {}): Promise<T> {
  const headers = new Headers(options.headers);
  headers.set('Accept', 'application/json');
  if (options.body) headers.set('Content-Type', 'application/json');
  const response = await fetch(path, { ...options, headers, credentials: 'same-origin' });
  if (!response.ok) {
    const raw = await response.text();
    let issue: Issue = {};
    try {
      const parsed = parse(raw);
      if (parsed && typeof parsed === 'object') issue = parsed as Issue;
    } catch { /* Non-JSON transport errors retain the HTTP status. */ }
    if (response.status === 401 && path !== '/api/v1/session/local' && typeof window !== 'undefined') {
      window.dispatchEvent(new Event(sessionExpiredEvent));
    }
    throw new ApiError(response.status, issue);
  }
  if (response.status === 204) return undefined as T;
  const text = await response.text();
  return parse(text, (key, value) => isLosslessNumber(value) && !['code', 'errno', 'hitcode', 'upstream_request_id'].includes(key) ? Number(value) : value) as T;
}

export function readBuild(signal?: AbortSignal) {
  return api<components['schemas']['Build']>('/api/v1/version', {signal});
}
