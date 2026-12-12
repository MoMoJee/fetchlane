import { useState, type ReactNode } from 'react';
import { Link } from 'react-router';
import type { components } from '../api/generated';
import { Gauge } from './Charts';
import { LogTable, TaskLog } from './Logs';
import type { Fields, HostAlert } from './Management';
import { engineNames, formatRate } from './transfers';

type Activity = components['schemas']['DownloadActivity'];
type UserUsage = { id: string; name: string; used_bytes: string; quota_bytes: string };
type LiveTask = Parameters<typeof TaskLog>[0]['items'][number];

export function AdminOverview({
  queue,
  storage,
  traffic,
  downloaders,
  activity,
  byDownloader,
  users,
  alerts,
  tasks,
  loading,
  diagnostics,
}: {
  queue: Record<string, number>;
  storage: Fields;
  traffic?: Fields;
  downloaders: { id: string; available: boolean; running: number; slots: number }[];
  activity?: Activity;
  byDownloader?: Record<string, Activity>;
  users?: UserUsage[];
  alerts?: HostAlert[];
  tasks?: LiveTask[];
  loading: ReactNode;
  diagnostics: ReactNode;
}) {
  const rateKey = 'retrieved_bytes_per_second';
  const retrieveStatus = (traffic?.field_status as Record<string, string> | undefined)?.[rateKey];
  const retrieve = traffic?.[rateKey];
  const activeEngines = downloaders.filter((engine) => engine.available || engine.running > 0);
  return (
    <div className="operations-dashboard">
      {alerts?.length ? (
        <section className="ops-alerts" aria-label="当前告警" role="alert">
          <h2>当前告警</h2>
          <ul>
            {alerts.map((alert) => (
              <li key={alert.code + '-' + alert.object}>
                <strong>{alertNames[alert.code] ?? engineNames[alert.object] ?? alert.object}</strong> ·{' '}
                {alert.action}
              </li>
            ))}
          </ul>
        </section>
      ) : null}
      <div className="live-cards">
        <div>
          <span>下载总速</span>
          <strong>{formatRate(activity?.bytes_per_second)}</strong>
          <RateCoverage activity={activity} />
        </div>
        <div>
          <span>用户取回速率</span>
          <strong>
            {retrieveStatus === 'stale'
              ? '采样过期'
              : formatRate(typeof retrieve === 'number' ? retrieve : null)}
          </strong>
        </div>
        <Link to="/admin/queue?status=active">
          <span>运行中任务</span>
          <strong>{queue.running ?? '—'}</strong>
        </Link>
        <Link to="/admin/queue?status=queued">
          <span>排队任务</span>
          <strong>{queue.queued ?? '—'}</strong>
        </Link>
      </div>
      <section className="ops-section">
        <div className="list-heading">
          <h2>下载器速率</h2>
          <Link to="/admin/downloaders">管理下载器</Link>
        </div>
        {activeEngines.length ? (
          <LogTable label="下载器速率" columns={['下载器', '运行 / 槽位', '下载速率']}>
            {activeEngines.map((engine) => {
              const sample = byDownloader?.[engine.id];
              return (
                <tr key={engine.id}>
                  <td>
                    <Link to={`/admin/queue?backend=${encodeURIComponent(engine.id)}`}>
                      {engineNames[engine.id] ?? engine.id}
                    </Link>
                  </td>
                  <td>
                    {engine.running} / {engine.slots}
                  </td>
                  <td>
                    {formatRate(sample?.bytes_per_second ?? (byDownloader && !sample ? 0 : null))}{' '}
                    <RateCoverage activity={sample} />
                  </td>
                </tr>
              );
            })}
          </LogTable>
        ) : (
          <p>暂无可用下载器。</p>
        )}
      </section>
      <section className="ops-section">
        <div className="list-heading">
          <h2>活动任务</h2>
          <Link to="/admin/queue">全部任务</Link>
        </div>
        {loading}
        {tasks?.length === 0 && <p>当前没有活动任务。</p>}
        {tasks && <TaskLog items={tasks} admin live />}
      </section>
      <div className="ops-usage">
        <section className="ops-section">
          <div className="list-heading">
            <h2>存储占用</h2>
            <Link to="/admin/storage">查看存储</Link>
          </div>
          <Gauge
            label="成品与打包"
            value={storage.persistent_used_bytes}
            max={storage.persistent_budget_bytes}
            unit="bytes"
          />
          <Gauge
            label="SSD 暂存"
            value={storage.staging_used_bytes}
            max={storage.ssd_budget_bytes}
            unit="bytes"
          />
          {storage.raid_staging_budget_bytes != null && (
            <Gauge
              label="RAID 暂存"
              value={storage.raid_staging_used_bytes}
              max={storage.raid_staging_budget_bytes}
              unit="bytes"
            />
          )}
        </section>
        <section className="ops-section">
          <div className="list-heading">
            <h2>用户占用排行</h2>
            <Link to="/admin/users">查看用户</Link>
          </div>
          {users?.length ? (
            users.map((user) => (
              <div className="user-usage-row" key={user.id}>
                <Link to={`/admin/users/${user.id}`}>{user.name}</Link>
                <Gauge label="占用 / 配额" value={user.used_bytes} max={user.quota_bytes} unit="bytes" />
              </div>
            ))
          ) : (
            <p>{users ? '暂无文件占用。' : '未采集'}</p>
          )}
        </section>
      </div>
      <Diagnostics>{diagnostics}</Diagnostics>
    </div>
  );
}

function RateCoverage({ activity }: { activity?: Activity }) {
  return activity && activity.downloading > activity.sampled ? (
    <small>
      已采集 {activity.sampled} / {activity.downloading} 项
    </small>
  ) : null;
}

function Diagnostics({ children }: { children: ReactNode }) {
  const [open, setOpen] = useState(false);
  return (
    <details className="ops-diagnostics" onToggle={(event) => setOpen(event.currentTarget.open)}>
      <summary>资源趋势与系统诊断</summary>
      {open && children}
    </details>
  );
}

const alertNames: Record<string, string> = {
  telemetry_missing: '主机指标缺失',
  telemetry_stale: '主机指标采样过期',
  ssd_stop: 'SSD 达到暂停水位',
  ssd_paused: 'SSD 暂停派发',
  ssd_warning: 'SSD 暂存空间偏紧',
  raid_low_space: 'RAID 剩余空间不足',
};
