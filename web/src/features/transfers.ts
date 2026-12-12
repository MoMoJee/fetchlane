export function identifyLink(value: string) {
  const scheme = /^([a-z][a-z0-9+.-]*):/i.exec(value)?.[1].toLowerCase() ?? '';
  if (scheme === 'http' || scheme === 'https') {
    try {
      const url = new URL(value);
      if (['pan.baidu.com', 'yun.baidu.com'].includes(url.hostname))
        return { kind: 'baidu_share', scheme: 'baidu_share' };
      if (/\.torrent$/i.test(url.pathname)) return { kind: 'torrent_url', scheme: 'torrent_url' };
    } catch {
      return { kind: 'url', scheme: '' };
    }
  }
  return { kind: 'url', scheme };
}

export async function encodeTorrent(file: File) {
  const bytes = new Uint8Array(await file.arrayBuffer());
  let data = '';
  for (let start = 0; start < bytes.length; start += 8192)
    data += String.fromCharCode(...bytes.subarray(start, start + 8192));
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

export const stateNames: Record<string, string> = {
  queued: '排队中',
  dispatching: '派发中',
  running: '下载中',
  reconciling: '正在核对进度',
  finalizing: '正在保存',
  ready: '已完成',
  failed: '失败',
  cancel_requested: '取消中',
  cancelled: '已取消',
};
export const engineNames: Record<string, string> = {
  xunlei: '迅雷',
  baidu: '百度网盘',
  aria2: 'aria2',
  fixture: '测试下载器',
};
export const selectionReasons: Record<string, string> = {
  only_eligible: '仅此下载器符合条件',
  manual: '用户指定',
  automatic_failover: '自动切换下载器',
  bt_xunlei_preferred: '公开 BT 优先使用迅雷',
  cold_start: '历史样本不足，尝试可用下载器',
  measured_throughput: '按实测速率和负载选择',
  eligible_capacity: '符合要求且有空闲位置',
};
