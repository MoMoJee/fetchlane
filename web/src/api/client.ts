import type { components } from './generated';

export async function readBuild(signal?: AbortSignal): Promise<components['schemas']['Build']> {
  const response = await fetch('/api/v1/version', { signal, headers: { Accept: 'application/json' } });
  if (!response.ok) throw new Error(`HTTP ${response.status}`);
  return response.json() as Promise<components['schemas']['Build']>;
}
