import { TaskRoutes } from './TaskRoutes';
import { DiskGauge, Gauge } from './Charts';
import { Icon } from '../app/Artwork';
import { useQuery } from '@tanstack/react-query';
import { useEffect, useRef, useState } from 'react';
import { Link } from 'react-router';
import { LogTable, SubmissionDetails } from './Logs';
import { api, type Issue, type Session } from '../api/client';
import { ErrorMessage, IssueMessage } from '../app/App';
import { engineNames, stateNames, selectionReasons, formatBytes } from './transfers';
import { metricAxis, metricValue } from './metrics-display';
import type { components } from '../api/generated';

export type Fields = Record<string, unknown>;
export type HostAlert = { code: string; object: string; action: string };
export type History = {
  from: number;
  to: number;
  items: { minute: number; source: string; samples: number; mean: number; peak: number }[];
};

const mainSeries = [
  ['host.cpu_percent', '整机 CPU', '%'],
  ['host.io_wait_percent', 'I/O 等待', '%'],
  ['host.memory_used_kib', '内存用量', 'KiB'],
  ['host.receive_bytes_per_second', '网口下行', 'B/s'],
  ['host.send_bytes_per_second', '网口上行', 'B/s'],
  ['traffic.retrieved_bytes_per_second', '用户取回', 'B/s'],
  ['process.cpu_cores', '应用 CPU', '核'],
  ['process.rss_kib', '应用常驻内存', 'KiB'],
  ['process.process_threads', '应用线程', '个'],
  ['traffic.archive_bytes_per_second', 'ZIP 取回', 'B/s'],
] as const;

function TrendCanvas({ history, field, label }: { history: History; field: string; label: string }) {
  const chart = useRef<HTMLCanvasElement>(null);
  useEffect(() => {
    const node = chart.current;
    const canvas = node?.getContext('2d');
    if (!node || !canvas) return;
    const peak = Math.max(1, ...history.items.map((point) => point.peak));
    const axisValue = metricAxis(field, peak);
    const span = Math.max(60, history.to - history.from);
    const tickTime = new Intl.DateTimeFormat(
      'zh-CN',
      span > 86400 ? { month: 'numeric', day: 'numeric' } : { hour: '2-digit', minute: '2-digit', hour12: false },
    );
    function draw() {
      if (!node || !canvas) return;
      const width = node.clientWidth;
      const height = 200;
      const ratio = window.devicePixelRatio || 1;
      node.width = width * ratio;
      node.height = height * ratio;
      canvas.scale(ratio, ratio);
      canvas.font = '11px system-ui, sans-serif';
      const ticks = [1, 0.75, 0.5, 0.25, 0];
      const left = Math.ceil(Math.max(...ticks.map((part) => canvas.measureText(axisValue(peak * part)).width))) + 10;
      const right = Math.max(left + 1, width - 12);
      const top = 14;
      const bottom = height - 26;
      const xAt = (minute: number) => left + ((right - left) * (minute - history.from)) / span;
      const yAt = (value: number) => bottom - ((bottom - top) * value) / peak;
      canvas.strokeStyle = '#d4dcf0';
      canvas.fillStyle = '#52617a';
      for (const part of ticks) {
        const y = yAt(peak * part);
        canvas.beginPath();
        canvas.moveTo(left, y);
        canvas.lineTo(right, y);
        canvas.stroke();
        canvas.fillText(axisValue(peak * part), 0, y + 4);
      }
      for (const part of [0, 0.5, 1]) {
        const minute = history.from + span * part;
        const caption = tickTime.format(new Date(minute * 1000));
        const textWidth = canvas.measureText(caption).width;
        const x = part === 0 ? left : part === 1 ? right - textWidth : xAt(minute) - textWidth / 2;
        canvas.fillText(caption, x, height - 7);
      }
      for (const series of ['peak', 'mean'] as const) {
        canvas.strokeStyle = canvas.fillStyle = series === 'peak' ? '#c47a13' : '#2458dc';
        canvas.lineWidth = series === 'peak' ? 1.6 : 2.4;
        canvas.setLineDash(series === 'peak' ? [4, 3] : []);
        canvas.beginPath();
        let previous: number | undefined;
        for (const point of history.items) {
          const x = xAt(point.minute),
            y = yAt(point[series]);
          if (previous !== undefined && point.minute - previous === 60) canvas.lineTo(x, y);
          else {
            canvas.moveTo(x, y);
            canvas.fillRect(x - 1.5, y - 1.5, 3, 3);
          }
          previous = point.minute;
        }
        canvas.stroke();
      }
    }
    draw();
    const resize = new ResizeObserver(draw);
    resize.observe(node);
    return () => resize.disconnect();
  }, [history, field]);
  return (
    <canvas
      ref={chart}
      style={{ width: '100%', height: 200 }}
      role="img"
      aria-label={`${label}趋势，横轴为采样时间，纵轴为${label}`}
    />
  );
}

export function ResourceHistory({ downloaders }: { downloaders: string[] }) {
  const [window, setWindow] = useState('1h');
  const [series, setSeries] = useState('host.cpu_percent');
  const choices = [
    ...mainSeries,
    ...downloaders.flatMap((id) => [
      [`backend.${id}.cpu_cores`, `${id} CPU`, '核'],
      [`backend.${id}.memory_bytes`, `${id} 内存`, 'B'],
      [`backend.${id}.pids`, `${id} 进程与线程`, '个'],
      [`backend.${id}.receive_bytes_per_second`, `${id} 下行`, 'B/s'],
      [`backend.${id}.send_bytes_per_second`, `${id} 上行`, 'B/s'],
    ]),
    ...['root', 'raid', 'ssd'].flatMap((id) => [
      [`disk.${id}.disk_read_bytes_per_second`, `${id.toUpperCase()} 读`, 'B/s'],
      [`disk.${id}.disk_write_bytes_per_second`, `${id.toUpperCase()} 写`, 'B/s'],
      [`disk.${id}.disk_available_bytes`, `${id.toUpperCase()} 可用空间`, 'B'],
      [`disk.${id}.disk_read_latency_ms`, `${id.toUpperCase()} 读延迟`, 'ms'],
      [`disk.${id}.disk_write_latency_ms`, `${id.toUpperCase()} 写延迟`, 'ms'],
    ]),
  ];
  const query = useQuery({
    queryKey: ['admin-history', window, series],
    queryFn: ({ signal }) =>
      api<History>(`/api/v1/admin/history?${new URLSearchParams({ window, series })}`, { signal }),
    refetchInterval: 30_000,
  });
  const label = choices.find((item) => item[0] === series)?.[1] ?? '资源';
  const field = series.split('.').at(-1) ?? '';
  const data = query.data;
  const current = data?.items.at(-1);
  return (
    <section className="trend-panel">
      <div className="list-heading">
        <h2>资源趋势</h2>
        <div className="filter-bar">
          <label>
            指标
            <select value={series} onChange={(e) => setSeries(e.target.value)}>
              {choices.map(([key, label]) => (
                <option value={key} key={key}>
                  {label}
                </option>
              ))}
            </select>
          </label>
          <label>
            窗口
            <select value={window} onChange={(e) => setWindow(e.target.value)}>
              <option value="1h">最近 1 小时</option>
              <option value="24h">最近 24 小时</option>
              <option value="7d">最近 7 天</option>
            </select>
          </label>
        </div>
      </div>
      {query.isPending && <p role="status">读取历史趋势…</p>}
      {query.isError && <ErrorMessage error={query.error} />}
      {data && !current && <p>此指标暂无有效样本。</p>}
      {data && current && (
        <>
          <div className="legend">
            <span>分钟均值</span>
            <span>分钟峰值</span>
          </div>
          <TrendCanvas history={data} field={field} label={label} />
          <p className="task-meta">
            最近分钟平均 {metricValue(field, current.mean)} · 区间最高{' '}
            {metricValue(field, Math.max(...data.items.map((point) => point.peak)))} ·{' '}
            {metricValue('source', current.source)} · {new Date(current.minute * 1000).toLocaleString()}
          </p>
          <details>
            <summary>查看采样数据</summary>
            <SampleTable key={series + window} history={data} field={field} />
          </details>
        </>
      )}
    </section>
  );
}

export function AdminAudit() {
  const [before, setBefore] = useState('');
  const [action, setAction] = useState('');
  const query = useQuery({
    queryKey: ['admin-audit', before, action],
    queryFn: ({ signal }) =>
      api<{
        items: {
          id: number;
          actor_id: string;
          actor_name?: string;
          action: string;
          subject_id: string;
          created_at: number;
          detail?: unknown;
        }[];
        next_cursor: string;
      }>(`/api/v1/admin/audit?${new URLSearchParams({ before, action })}`, { signal }),
  });
  const actions: Record<string, string> = {
    user_created: '创建用户',
    password_reset: '重置密码',
    user_disabled: '停用账号',
    policy_updated: '用户策略更新',
    user_status_changed: '账号状态更新',
    downloader_slots_changed: '后端槽位变更',
    downloader_account_action: '下载器账号操作',
    task_dispatched: '任务派发',
    task_failover: '任务自动改派',
    file_expired: '文件到期回收',
    file_removed: '用户删除文件',
    token_issued: '签发 Token',
    token_revoked: '撤销 Token',
    staging_reclaimed: '暂存回收',
  };
  return (
    <>
      <div className="list-heading">
        <h2>审计记录</h2>
        <label>
          动作
          <select
            value={action}
            onChange={(event) => {
              setAction(event.target.value);
              setBefore('');
            }}
          >
            <option value="">全部动作</option>
            {Object.entries(actions).map(([value, label]) => (
              <option key={value} value={value}>
                {label}
              </option>
            ))}
          </select>
        </label>
      </div>
      {query.isPending && <p role="status">读取审计…</p>}
      {query.isError && <ErrorMessage error={query.error} />}
      {query.data?.items.length ? (
        <LogTable label="审计记录" columns={['时间', '动作', '操作人', '对象', '详情']}>
          {query.data.items.map((e) => (
            <tr role="row" key={e.id}>
              <td role="cell" data-label="时间" className="log-time">
                {new Date(e.created_at * 1000).toLocaleString('zh-CN', { hour12: false })}
              </td>
              <td role="cell" data-label="动作" className="log-title">
                <strong>{actions[e.action] ?? e.action}</strong>
              </td>
              <td role="cell" data-label="操作人">
                {e.actor_name || e.actor_id || '系统'}
              </td>
              <td role="cell" data-label="对象">
                {e.subject_id}
              </td>
              <td role="cell" data-label="详情" className="log-actions">
                {e.detail != null ? (
                  <details>
                    <summary>原始记录</summary>
                    {e.action === 'task_dispatched' && <DispatchSummary detail={e.detail} />}
                    <pre>{JSON.stringify(e.detail, null, 2)}</pre>
                  </details>
                ) : (
                  '—'
                )}
              </td>
            </tr>
          ))}
        </LogTable>
      ) : null}
      {query.data?.items.length === 0 && <p>暂无记录。</p>}
      {before && (
        <button className="secondary" onClick={() => setBefore('')}>
          返回最新
        </button>
      )}
      {query.data?.next_cursor && (
        <button className="secondary" onClick={() => setBefore(query.data?.next_cursor ?? '')}>
          下一页
        </button>
      )}
    </>
  );
}

export function AdminStorage({ showFields }: { showFields: (fields: Fields) => React.ReactNode }) {
  const query = useQuery({
    queryKey: ['admin-storage'],
    queryFn: ({ signal }) =>
      api<{
        sampled_at: string;
        accounting: Fields;
        disks: Record<string, Fields>;
        pressure?: { mode: string; reason: string; target: number; candidates: number; reclaimable: number };
        last_cleanup_at: number | null;
      }>('/api/v1/admin/storage', { signal }),
    refetchInterval: 5000,
  });
  const names: Record<string, string> = { root: '系统盘', raid: '持久 RAID', ssd: 'NVMe 暂存' };
  return (
    <>
      <h2>存储</h2>
      {query.isPending && <p role="status">读取存储…</p>}
      {query.isError && <ErrorMessage error={query.error} />}
      {query.data && (
        <>
          <div className="metrics">
            <section>
              <h3>应用账本</h3>
              {query.data.pressure && (
                <p>
                  空间清理 ·{' '}
                  {query.data.pressure.mode === 'full'
                    ? '归档及已取回文件'
                    : query.data.pressure.mode === 'zip'
                      ? '仅归档'
                      : '预演'}{' '}
                  · 恢复目标 {formatBytes(query.data.pressure.target)} · 可回收 {query.data.pressure.candidates} 项，
                  {formatBytes(query.data.pressure.reclaimable)} ·{' '}
                  {new Map(
                    Object.entries({
                      normal: '正常',
                      budget: '预算紧张',
                      queued: '任务等待',
                      physical: '磁盘紧张',
                      external: '外部占用',
                      pending: '等待回收',
                      protected: '无可清理文件',
                      quota_limit: '请核查配额',
                      check_failed: '检查失败',
                    }),
                  ).get(query.data.pressure.reason)}
                </p>
              )}
              <Gauge
                label="剩余预算"
                value={query.data.accounting.persistent_remaining_bytes}
                max={query.data.accounting.persistent_budget_bytes}
                unit="bytes"
              />
              {showFields(query.data.accounting)}
              <p>
                最近清理{' '}
                {query.data.last_cleanup_at ? new Date(query.data.last_cleanup_at * 1000).toLocaleString() : '暂无记录'}
              </p>
            </section>
            {Object.entries(query.data.disks).map(([id, fields]) => (
              <section key={id}>
                <h3>{names[id] ?? id}</h3>
                <DiskGauge fields={fields} />
                {showFields(fields)}
              </section>
            ))}
          </div>
        </>
      )}
    </>
  );
}

type TaskFailover = Omit<components['schemas']['TaskFailover'], 'error'> & { error?: Issue | null };
export function FailoverNotice({ failover }: { failover?: TaskFailover }) {
  if (!failover) return null;
  const names: Record<string, string> = { xunlei: '迅雷', aria2: 'aria2', baidu: '百度网盘' };
  const status = { stopping: '正在停止原下载器', requeued: '已进入自动改派', aborted: '自动改派已中止' }[
    failover.status
  ];
  return (
    <details>
      <summary>
        {status} · {names[failover.previous_backend] ?? failover.previous_backend} ·{' '}
        {failover.cause === 'no_progress' ? '60 秒无进展' : '原生任务失败'}
      </summary>
      {failover.error && <IssueMessage issue={failover.error} />}
    </details>
  );
}

export function AdminTaskDetail({ id }: { id: string }) {
  const query = useQuery({
    queryKey: ['admin-task', id],
    queryFn: ({ signal }) =>
      api<{
        task: {
          title?: string;
          status: string;
          progress: number;
          received_bytes?: string;
          total_bytes?: string;
          speed_bps?: number;
          error?: Issue;
          native_state?: string;
          failover?: TaskFailover;
          routing?: components['schemas']['TaskRouting'];
        };
        submission?: components['schemas']['TaskSubmission'];
        owner_id: string;
        owner_name: string;
        requested_backend: string;
        learning?: { backend: string; count: number; manual: number; wins: number; since: number }[];
        selection_reason: string;
        staging_volume: string;
        source_host: string;
        retries: number;
      }>(`/api/v1/admin/tasks/${id}`, { signal }),
    refetchInterval: 3000,
  });
  const data = query.data;
  return (
    <>
      <Link to="/admin/queue">返回任务列表</Link>
      {query.isPending && <p role="status">读取任务…</p>}
      {query.isError && <ErrorMessage error={query.error} />}
      {data && (
        <section className="trend-panel">
          <h2>{data.task.title || id}</h2>
          <p>
            {stateNames[data.task.status] ?? data.task.status} · {data.task.progress.toFixed(1)}% ·{' '}
            {formatBytes(data.task.received_bytes)} / {formatBytes(data.task.total_bytes)}
          </p>
          <p>
            速率 {data.task.speed_bps == null ? '未提供' : `${formatBytes(data.task.speed_bps)}/s`} · 重试{' '}
            {data.retries} 次
          </p>
          <p>
            用户 <Link to={`/admin/users/${data.owner_id}`}>{data.owner_name || data.owner_id}</Link> · 暂存{' '}
            {data.staging_volume.toUpperCase()}
          </p>
          <p>
            来源 {data.source_host || '未提供'} · 选择{' '}
            {engineNames[data.requested_backend] ?? (data.requested_backend || '智能')} · 原因{' '}
            {selectionReasons[data.selection_reason] ?? (data.selection_reason || '未记录')}
          </p>
          {data.learning?.map((row) => (
            <p key={row.backend}>
              {engineNames[row.backend] ?? row.backend} · 自 {new Date(row.since * 1000).toLocaleDateString('zh-CN')}{' '}
              起同来源 {row.count} 条样本，完成 {row.wins} 次，该用户手动停路 {row.manual} 次
            </p>
          ))}
          {data.task.native_state && <p>原生状态 {data.task.native_state}</p>}
          {data.task.error && <IssueMessage issue={data.task.error} />}
          <FailoverNotice failover={data.task.failover} />
          <TaskRoutes routing={data.task.routing} />
          <SubmissionDetails submission={data.submission} />
        </section>
      )}
    </>
  );
}

export function SlotForm({
  id,
  slots,
  capacity,
  session,
  onSaved,
}: {
  id: string;
  slots: number;
  capacity: number;
  session: Session;
  onSaved: () => void;
}) {
  const [message, setMessage] = useState('');
  const [error, setError] = useState<unknown>();
  const [pending, setPending] = useState(false);
  return (
    <form
      onSubmit={async (event) => {
        event.preventDefault();
        if (pending) return;
        const value = new FormData(event.currentTarget).get('slots');
        setPending(true);
        setMessage('');
        setError(undefined);
        try {
          await api(`/api/v1/admin/downloaders/${id}/slots`, {
            method: 'PATCH',
            headers: { 'X-CSRF-Token': session.csrf },
            body: JSON.stringify({ slots: Number(value) }),
          });
          setMessage('槽位已保存');
          onSaved();
        } catch (problem) {
          setError(problem);
        } finally {
          setPending(false);
        }
      }}
    >
      <label>
        平台任务槽
        <input name="slots" type="number" min="1" max={capacity} defaultValue={slots} required />
      </label>
      <button disabled={pending}>保存槽位</button>
      {message && <p role="status">{message}</p>}
      {error != null && <ErrorMessage error={error} />}
    </form>
  );
}

type TokenScope = components['schemas']['TokenScope'];
const scopeLabels: Record<TokenScope, string> = {
  submit: '提交任务',
  read: '查看与取回',
  archives: '管理压缩包',
  cancel: '取消任务',
  delete: '删除文件',
  'source:read': '查看原始来源',
  'tokens:read': '查看我的 Token 列表',
};
const tokenScopes = Object.keys(scopeLabels) as TokenScope[];

export function TokenScopes({ busy }: { busy: boolean }) {
  const [selected, setSelected] = useState(tokenScopes);
  function toggle(scope: TokenScope, checked: boolean) {
    setSelected((current) =>
      checked
        ? [...current, scope]
        : current.filter((item) => item !== scope && !(scope === 'read' && item === 'source:read')),
    );
  }
  const valid = selected.length > 0;
  return (
    <>
      <fieldset className="token-scopes">
        <legend>Token 权限</legend>
        {tokenScopes.map((code) => (
          <label key={code}>
            <input
              type="checkbox"
              name="scope"
              value={code}
              checked={selected.includes(code)}
              disabled={code === 'source:read' && !selected.includes('read')}
              onChange={(event) => toggle(code, event.target.checked)}
            />
            {scopeLabels[code]}
          </label>
        ))}
      </fieldset>
      <p className="task-meta">
        查看原始来源需同时勾选“查看与取回”。原始链接可能含提取码或签名。Token 列表只显示权限、有效期等信息。
      </p>
      {!valid && <p role="alert">请至少选择一项权限。</p>}
      <button disabled={busy || !valid}>签发</button>
    </>
  );
}

export function OwnTokens({ session }: { session: Session }) {
  const route = '/api/v1/tokens';
  const query = useQuery({
    queryKey: ['own-tokens'],
    queryFn: ({ signal }) =>
      api<{
        items: {
          id: string;
          label: string;
          expires_at: number;
          revoked_at: number | null;
          scopes: TokenScope[] | null;
          last_used_at?: number;
        }[];
      }>(route, { signal }),
  });
  const [copied, setCopied] = useState(false);
  const [created, setCreated] = useState<{ id: string; token: string }>();
  const [error, setError] = useState<unknown>();
  const [busy, setBusy] = useState(false);
  async function submit(method: string, url: string, body?: unknown) {
    if (busy) return;
    setBusy(true);
    setError(undefined);
    try {
      const response = await api<{ id: string; token: string }>(url, {
        method,
        headers: { 'X-CSRF-Token': session.csrf },
        body: body ? JSON.stringify(body) : undefined,
      });
      if (method === 'POST') {
        setCopied(false);
        setCreated(response);
      } else if (url.endsWith('/' + created?.id)) setCreated(undefined);
      await query.refetch();
    } catch (problem) {
      setError(problem);
    } finally {
      setBusy(false);
    }
  }
  return (
    <section className="panel wide">
      <h1>
        <Icon name="key" />
        我的 API Token
      </h1>
      <form
        onSubmit={(event) => {
          event.preventDefault();
          const form = new FormData(event.currentTarget);
          void submit('POST', route, {
            label: form.get('label'),
            days: Number(form.get('days')),
            scopes: form.getAll('scope'),
          });
        }}
      >
        <label>
          用途
          <input name="label" maxLength={100} required />
        </label>
        <label>
          有效期（天）
          <input name="days" type="number" min="1" max="90" defaultValue="30" required />
        </label>
        <TokenScopes busy={busy} />
      </form>
      {created && (
        <section className="trend-panel" aria-label="一次性 Token">
          <p>关闭后无法再次查看，请先复制 Token。</p>
          <label>
            Token 明文
            <input readOnly value={created.token} />
          </label>
          <button
            onClick={() =>
              void navigator.clipboard
                .writeText(created.token)
                .then(() => setCopied(true))
                .catch(setError)
            }
          >
            {copied ? '已复制' : '复制'}
          </button>{' '}
          <button className="secondary" onClick={() => setCreated(undefined)}>
            关闭
          </button>
        </section>
      )}
      {error != null && <ErrorMessage error={error} />} {query.isError && <ErrorMessage error={query.error} />}
      <ul className="record-list">
        {query.data?.items.map((item) => (
          <li key={item.id}>
            <strong>{item.label}</strong>
            <p className="task-meta">
              到期 {new Date(item.expires_at * 1000).toLocaleDateString()} ·{' '}
              {item.scopes?.map((scope) => scopeLabels[scope] ?? scope).join(' / ') ?? '旧版权限'}
              {item.last_used_at && ` · 最近调用 ${new Date(item.last_used_at * 1000).toLocaleString()}`}
            </p>
            {item.revoked_at ? (
              '已撤销'
            ) : (
              <button
                className="secondary"
                disabled={busy}
                onClick={() => void submit('DELETE', `${route}/${item.id}`)}
              >
                撤销
              </button>
            )}
          </li>
        ))}
      </ul>
    </section>
  );
}

function SampleTable({ history, field }: { history: History; field: string }) {
  const [page, setPage] = useState(0);
  const latest = [...history.items].reverse();
  const start = Math.min(page, Math.max(0, Math.ceil(latest.length / 30) - 1)) * 30;
  return (
    <>
      <table>
        <thead>
          <tr>
            <th>时间</th>
            <th>均值</th>
            <th>峰值</th>
            <th>样本数</th>
          </tr>
        </thead>
        <tbody>
          {latest.slice(start, start + 30).map((p) => (
            <tr key={p.minute}>
              <td>{new Date(p.minute * 1000).toLocaleString()}</td>
              <td>{metricValue(field, p.mean)}</td>
              <td>{metricValue(field, p.peak)}</td>
              <td>{p.samples}</td>
            </tr>
          ))}
        </tbody>
      </table>
      <div className="actions">
        {start > 0 && (
          <button className="secondary" onClick={() => setPage(page - 1)}>
            较新
          </button>
        )}
        {start + 30 < latest.length && (
          <button className="secondary" onClick={() => setPage(page + 1)}>
            较早
          </button>
        )}
      </div>
    </>
  );
}

function DispatchSummary({ detail }: { detail: unknown }) {
  const { backend, reason, volume } = detail as Record<string, string>;
  return (
    <p>
      {engineNames[backend] ?? backend} · {selectionReasons[reason] ?? reason} · {volume?.toUpperCase()}
    </p>
  );
}
