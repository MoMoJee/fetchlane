import { formatBytes } from './transfers';

export const metricLabels: Record<string, string> = {
  queued: '排队',
  running: '运行',
  failed: '失败',
  persistent_used_bytes: '持久卷占用',
  persistent_budget_bytes: '持久卷预算',
  persistent_remaining_bytes: '持久卷可用预算',
  ssd_budget_bytes: 'SSD 预算',
  reserved_bytes: '容量预留',
  staging_used_bytes: 'SSD 暂存占用',
  raid_staging_budget_bytes: 'RAID 暂存预算',
  raid_staging_used_bytes: 'RAID 暂存占用',
  raid_staging_reserved_bytes: 'RAID 暂存预留',
  file_bytes: '成品占用',
  zip_bytes: 'ZIP 占用',
  expiring_in_hour_bytes: '一小时内到期',
  expired_bytes: '已到期待清理',
  ssd_stop_at_bytes: 'SSD 暂停水位',
  ssd_resume_at_bytes: 'SSD 恢复水位',
  ssd_paused: 'SSD 暂停派发',
  ssd_reserved_download_bytes: 'SSD 下载预留',
  ssd_reserved_zip_bytes: 'SSD ZIP 预留',
  ssd_download_staging_bytes: 'SSD 下载暂存',
  ssd_zip_staging_bytes: 'SSD ZIP 暂存',
  pid: '进程 ID',
  go_goroutines: 'Go 协程',
  go_heap_bytes: 'Go 堆内存',
  host_threads: '整机线程（内核调度实体）',
  process_threads: 'FetchLane 进程线程',
  MemTotal_kib: '总内存',
  MemAvailable_kib: '可用内存',
  memory_used_kib: '已用内存',
  rss_kib: '常驻内存',
  SwapTotal_kib: '交换空间总量',
  SwapFree_kib: '可用交换空间',
  memory_bytes: '运行内存',
  memory_limit_bytes: '内存上限',
  memory_low_bytes: '内存保护额度',
  receive_bytes: '累计接收',
  send_bytes: '累计发送',
  receive_bytes_per_second: '下行速率',
  send_bytes_per_second: '上行速率',
  receive_errors: '接收错误数',
  send_errors: '发送错误数',
  receive_dropped: '接收丢包数',
  send_dropped: '发送丢包数',
  receive_link_percent: '下行链路占用',
  send_link_percent: '上行链路占用',
  link_speed_mbps: '链路标称速率',
  network_interface: '统计网口',
  network_source: '流量计量来源',
  network_status: '网络采集',
  cpu_status: 'CPU 采集',
  memory_status: '内存采集',
  cpu_percent: 'CPU 利用率',
  cpu_cores: 'CPU 使用核数',
  cpu_limit_cores: 'CPU 配额',
  cpu_usage_ns: 'CPU 累计耗时',
  cpu_usage_usec: 'CPU 累计耗时',
  cpu_throttled_usec: 'CPU 累计限流耗时',
  cpu_throttled_periods: 'CPU 限流次数',
  io_wait_percent: 'I/O 等待',
  logical_cores_percent: '各逻辑核利用率',
  pids: 'cgroup 进程及线程',
  process_count: '进程数',
  direct_process_count: 'cgroup 直属进程数',
  pids_limit: 'PID 上限',
  oom_events: '内存不足事件',
  oom_kill_events: '内存不足终止次数',
  disk_used_bytes: '磁盘已用',
  disk_available_bytes: '磁盘可用',
  disk_capacity_bytes: '磁盘容量',
  disk_read_bytes_per_second: '读取速率',
  disk_write_bytes_per_second: '写入速率',
  disk_read_latency_ms: '读延迟',
  disk_write_latency_ms: '写延迟',
  mounted: '已挂载',
  source: '来源',
  reason: '原因',
  status: '状态',
  sampled_at: '采集时间',
  retrieved_bytes: '应用累计取回',
  archive_bytes: '累计 ZIP 取回',
  retrieved_bytes_per_second: '应用取回速率',
  archive_bytes_per_second: 'ZIP 取回速率',
  source_bytes_per_second: '源站吞吐',
  p2p_upload_bytes_per_second: 'P2P 上传速率',
};

const states: Record<string, string> = {
  'host procfs collectors require Linux': '当前主机不支持 Linux 资源采集，无法显示 CPU、内存和网口数据。',
  'cgroup collectors require Linux': '当前主机不支持 Linux cgroup 采集',
  'disk collectors require Linux': '当前主机不支持 Linux 磁盘采集',
  available: '可用',
  missing: '未采集',
  stale: '过期',
  max: '无限制',
  procfs: 'Linux 进程信息',
  cgroup_v2: 'Linux cgroup v2',
  fetchlane_http: 'FetchLane HTTP 计量',
  aria2_rpc: 'aria2 RPC',
  'mountinfo/statfs/diskstats': 'Linux 挂载、容量和磁盘计数',
  cgroup_not_configured: '未配置 cgroup',
  cgroup_unreadable: 'cgroup 不可读',
  invalid_cgroup_path: 'cgroup 路径无效',
  disk_not_configured: '未配置磁盘采集',
  mountinfo_unreadable: '挂载信息不可读',
};

const decimal = new Intl.NumberFormat('zh-CN', { maximumFractionDigits: 2 });

export function metricValue(key: string, value: unknown): string {
  if (value == null) return '未采集';
  if (typeof value === 'string' && Object.hasOwn(states, value)) return states[value];
  if (typeof value === 'boolean') return value ? '是' : '否';
  if (key === 'sampled_at' && typeof value === 'string') return new Date(value).toLocaleString();
  if (key === 'logical_cores_percent' && typeof value === 'object') {
    return Object.entries(value)
      .map(([core, use]) => `${core} ${metricValue('cpu_percent', use)}`)
      .join(' · ');
  }
  const numeric =
    typeof value === 'number' || (typeof value === 'string' && value.trim() !== '') ? Number(value) : NaN;
  if (!Number.isFinite(numeric)) return typeof value === 'string' ? value : '未采集';
  if (key.endsWith('_bytes_per_second')) return `${formatBytes(numeric)}/s`;
  if (key.endsWith('_bytes')) return formatBytes(numeric);
  if (key.endsWith('_kib')) return formatBytes(numeric * 1024);
  if (key.endsWith('_ns') || key.endsWith('_usec')) {
    const seconds = numeric / (key.endsWith('_ns') ? 1e9 : 1e6);
    return seconds >= 1 ? `${decimal.format(seconds)} 秒` : `${decimal.format(seconds * 1000)} 毫秒`;
  }
  if (key.endsWith('_percent')) return `${decimal.format(numeric)}%`;
  if (key.endsWith('_ms')) return `${decimal.format(numeric)} 毫秒`;
  if (key.endsWith('_mbps'))
    return numeric >= 1000 ? `${decimal.format(numeric / 1000)} Gbit/s` : `${decimal.format(numeric)} Mbit/s`;
  if (key.endsWith('_cores')) return `${decimal.format(numeric)} 核`;
  return decimal.format(numeric);
}

// Axis labels share one unit, selected from the highest value in the view.
export function metricAxis(key: string, peak: number): (value: number) => string {
  const kib = key.endsWith('_kib');
  const rate = key.endsWith('_bytes_per_second');
  if (!kib && !rate && !key.endsWith('_bytes')) return (value) => metricValue(key, value);
  const factor = kib ? 1024 : 1;
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  const tier = Math.min(units.length - 1, Math.floor(Math.log(Math.max(1, peak * factor)) / Math.log(1024)));
  const scale = factor / 1024 ** tier;
  return (value) => `${decimal.format(value * scale)} ${units[tier]}${rate ? '/s' : ''}`;
}
