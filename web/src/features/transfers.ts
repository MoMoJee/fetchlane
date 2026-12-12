export function identifyLink(value: string) {
  const scheme = /^([a-z][a-z0-9+.-]*):/i.exec(value)?.[1].toLowerCase() ?? '';
  if (scheme === 'http' || scheme === 'https') {
    try {
      const url = new URL(value);
      if (['pan.baidu.com', 'yun.baidu.com'].includes(url.hostname)) return { kind: 'baidu_share', scheme: 'baidu_share' };
      if (/\.torrent$/i.test(url.pathname)) return { kind: 'torrent_url', scheme: 'torrent_url' };
    } catch { return { kind: 'url', scheme: '' }; }
  }
  return { kind: 'url', scheme };
}

export async function encodeTorrent(file: File) {
  const bytes = new Uint8Array(await file.arrayBuffer());
  let data = '';
  for (let start = 0; start < bytes.length; start += 8192) data += String.fromCharCode(...bytes.subarray(start, start + 8192));
  return btoa(data);
}

export function formatBytes(value?: string | number) {
  if (value == null) return '未提供';
  let amount = Number(value);
  let unit = 'B';
  for (const next of ['KiB', 'MiB', 'GiB', 'TiB']) {
    if (amount < 1024) break;
    amount /= 1024;
    unit = next;
  }
  return `${new Intl.NumberFormat('zh-CN', { maximumFractionDigits: unit === 'B' ? 0 : 2 }).format(amount)} ${unit}`;
}
