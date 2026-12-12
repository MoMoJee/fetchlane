import { Link } from 'react-router';
import { metricValue } from './metrics-display';
import type { Fields } from './Management';

function number(value: unknown) {
  const n = typeof value === 'number' || (typeof value === 'string' && value.trim()) ? Number(value) : NaN;
  return Number.isFinite(n) && n >= 0 ? n : undefined;
}
function reading(fields: Fields, key: string) {
  const state = (fields.field_status as Record<string, string> | undefined)?.[key] ?? fields.status;
  return state === 'stale' || state === 'missing' ? state : fields[key];
}
export function Gauge({
  label,
  value,
  max,
  unit = 'count',
  ring = false,
}: {
  label: string;
  value: unknown;
  max: unknown;
  unit?: 'count' | 'bytes' | 'kib' | 'percent';
  ring?: boolean;
}) {
  const n = number(value),
    limit = number(max);
  const pct = n != null && limit ? (100 * n) / limit : undefined;
  const display = (v: unknown) => metricValue('gauge_' + unit, v);
  const caption = display(value) + (unit === 'percent' || n == null ? '' : ` / ${display(max)}`);
  return (
    <div className={ring ? 'gauge donut' : 'gauge'}>
      <div>
        <span>{label}</span>
        <strong>{caption}</strong>
      </div>
      {pct != null ? (
        ring ? (
          <svg viewBox="0 0 48 48" aria-hidden="true">
            <circle cx="24" cy="24" r="19" />
            <circle cx="24" cy="24" r="19" pathLength="100" strokeDasharray={`${Math.min(pct, 100)} 100`} />
          </svg>
        ) : (
          <progress aria-label={label} max={100} value={Math.min(100, pct)} />
        )
      ) : null}
    </div>
  );
}
export function OverviewCharts({
  queue,
  storage,
  host,
}: {
  queue: Record<string, number>;
  storage: Fields;
  host: Fields;
}) {
  const groups = [
    ['running', '运行'],
    ['queued', '排队'],
    ['failed', '失败'],
  ];
  const total = groups.reduce((sum, [k]) => sum + queue[k], 0);
  const rates = [
    ['receive_bytes_per_second', '下行'],
    ['send_bytes_per_second', '上行'],
  ];
  const peak = Math.max(...rates.map(([key]) => number(reading(host, key)) ?? 0));
  return (
    <div className="dashboard">
      <div className="gauges">
        <Gauge label="CPU 利用率" value={reading(host, 'cpu_percent')} max={100} unit="percent" ring />
        <Gauge
          label="内存用量"
          value={reading(host, 'memory_used_kib')}
          max={reading(host, 'MemTotal_kib')}
          unit="kib"
          ring
        />
        <Gauge
          label="持久卷占用"
          value={storage.persistent_used_bytes}
          max={storage.persistent_budget_bytes}
          unit="bytes"
          ring
        />
        <Gauge
          label="SSD 暂存"
          value={storage.staging_used_bytes}
          max={storage.ssd_budget_bytes}
          unit="bytes"
          ring
        />
      </div>
      <div className="summary-grid">
        <section>
          <h2>任务分布</h2>
          <div className="stack" aria-hidden="true">
            {total > 0 && groups.map(([k]) => <span key={k} style={{ flex: queue[k] }} />)}
          </div>
          <div className="breakdown">
            {groups.map(([k, title]) => (
              <Link key={k} to={`/admin/queue?status=${k === 'running' ? 'active' : k}`}>
                {title} <strong>{queue[k]}</strong>
              </Link>
            ))}
          </div>
        </section>
        <section>
          <h2>网口流量</h2>
          {rates.map(([k, title]) => {
            const v = reading(host, k);
            return (
              <div className="rate" key={k}>
                <span>{title}</span>
                {number(v) != null ? (
                  <progress aria-label={title} value={Number(v)} max={peak || 1} />
                ) : (
                  <span />
                )}
                <strong>{metricValue(k, v)}</strong>
              </div>
            );
          })}
        </section>
      </div>
    </div>
  );
}
export function DiskGauge({ fields }: { fields: Fields }) {
  return (
    <Gauge
      label="磁盘占用"
      value={reading(fields, 'disk_used_bytes')}
      max={reading(fields, 'disk_capacity_bytes')}
      unit="bytes"
    />
  );
}
