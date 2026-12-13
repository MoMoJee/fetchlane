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
  surge: 'Surge',
  xunlei: '迅雷',
  baidu: '百度网盘',
  aria2: 'aria2',
  fixture: '测试下载器',
};
export const selectionReasons: Record<string, string> = {
  estimated_delivery_time: '按近期交付时间选择',
  resource_delivery_history: '按同一文件的交付记录选择',
  proxy_domain_hint: '域名规则提示优先尝试代理',
  proxy_network_hint: '源站 IP 网段提示优先尝试代理',
  race_winner: '竞速中先通过成品校验',
  race_primary_winner: '首选路径先通过成品校验',
  race_winner_rejected: '竞速成品复核失败后改用另一条路径',
  only_eligible: '仅此下载器符合条件',
  manual: '用户指定',
  automatic_failover: '自动切换下载器',
  bt_xunlei_preferred: '公开 BT 优先使用迅雷',
  cold_start: '历史样本不足，尝试可用下载器',
  measured_throughput: '按实测速率和负载选择',
  eligible_capacity: '符合要求且有空闲位置',
};

export function formatRate(value?: number | null) {
  return value == null ? '未采集' : `${formatBytes(value)}/s`;
}

export function downloadEntries(source: string) {
  const entries: { line: number; input: string }[] = [];
  for (const [index, raw] of source.replace(/\r\n?/g, '\n').split('\n').entries()) {
    const input = raw.trim();
    if (!input) continue;
    if (/^(?:提取码|访问码|密码|pwd)\s*[:：=]/i.test(input) && entries.length) {
      const previous = entries[entries.length - 1];
      const parsed = parsePastedSource(previous.input);
      if (parsed.baidu && !parsed.code) {
        previous.input += ` ${input}`;
        continue;
      }
    }
    entries.push({ line: index + 1, input });
  }
  return entries;
}

export function parsePastedSource(input: string) {
  const text = input
    .trim()
    .replace(/^[<《【（(]([^<>]+)[>》】）)]$/, '$1')
    .replace(/^链接\s*[:：]\s*/, '');
  const normalized = text.replace(/^(?=(?:pan|yun)\.baidu\.com\/)/i, 'https://');
  const share = /https?:\/\/(?:pan|yun)\.baidu\.com(?::\d+)?\/[^\s<>"'，。；、）】]+/i.exec(normalized);
  if (!share) return { value: normalized, baidu: false, code: '' };
  const value = share[0];
  const outside = normalized.slice(0, share.index) + ' ' + normalized.slice(share.index + value.length);
  // Preserve embedded URLs and reject two independent links on the same line.
  if (/(?:https?|s?ftp|magnet|thunder|ed2k):/i.test(outside)) return { value: '', baidu: false, code: '' };
  const code = /(?:提取码|访问码|密码|pwd)\s*[:：=]?\s*([0-9a-z]{4})(?![0-9a-z])/i.exec(outside)?.[1] ?? '';
  return { value, baidu: true, code };
}
