import { displayTaskRoute } from './TaskRoutes';
import { useState, type ReactNode } from 'react';
import { Link } from 'react-router';
import type { components } from '../api/generated';
import { Retrieve } from './Retrieve';
import { engineNames, formatBytes, formatRate, stateNames } from './transfers';

export function duration(ms: number) {
  const seconds = Math.floor(ms / 1000);
  const hours = Math.floor(seconds / 3600);
  const minutes = Math.floor(seconds / 60) % 60;
  return [
    hours && hours + ' 小时',
    minutes && minutes + ' 分',
    (seconds % 60 || seconds === 0) && (seconds % 60) + ' 秒',
  ]
    .filter(Boolean)
    .join(' ');
}

export function Savings({ value, detail }: { value?: components['schemas']['Task']['comparison']; detail?: boolean }) {
  if (!value) return null;
  const label = {
    direct: '服务器单连接测速',
    zero_rate: '单连接 30 秒无数据，按 24 小时估算',
    standard: '30 MB/s',
    baidu_transfer: '100 KB/s',
  }[value.method];
  const text = '大约为您节省了 ' + duration(value.saved_ms);
  return detail ? (
    <p>
      <strong>{text}</strong>
      <br />
      <small>
        对照（{label}）预计 {duration(value.baseline_ms)} · 实际用时 {duration(value.actual_ms)}
      </small>
    </p>
  ) : (
    <small style={{ display: 'block' }}>{text}</small>
  );
}

type Task = Pick<
  components['schemas']['Task'],
  | 'id'
  | 'title'
  | 'created_at'
  | 'status'
  | 'downloader_id'
  | 'progress'
  | 'received_bytes'
  | 'total_bytes'
  | 'speed_bps'
  | 'speed_source'
  | 'comparison'
  | 'average_bps'
  | 'sampled_at'
  | 'native_state'
  | 'queue_reason'
  | 'primary_file_id'
  | 'routing'
> & {
  owner_id?: string;
  owner_name?: string;
};

export function LogTable({ label, columns, children }: { label: string; columns: string[]; children: ReactNode }) {
  return (
    <div className="log-scroll">
      <table role="table" className="log-table" aria-label={label}>
        <thead role="rowgroup">
          <tr role="row">
            {columns.map((column) => (
              <th role="columnheader" scope="col" key={column}>
                {column}
              </th>
            ))}
          </tr>
        </thead>
        <tbody role="rowgroup">{children}</tbody>
      </table>
    </div>
  );
}

const baiduPhases: Record<string, string> = {
  transferring: '转存中',
  waiting_transfer: '等待百度处理',
  fetching_link: '获取下载链接',
  probing: '探测下载节点',
  downloading: '下载中',
  verifying: '校验中',
  cli_downloading: '使用百度 CLI 下载',
};

export function taskState(task: Task) {
  if (task.queue_reason === 'failover_stopping') return '切换中';
  if (task.status === 'running' && ['PHASE_TYPE_PAUSED', 'paused'].includes(task.native_state ?? '')) return '已暂停';
  if (
    task.status === 'running' &&
    task.downloader_id === 'baidu' &&
    task.native_state &&
    baiduPhases[task.native_state]
  )
    return baiduPhases[task.native_state];
  if (task.status === 'finalizing' && task.downloader_id === 'baidu') return '正在保存文件';
  return stateNames[task.status] ?? task.status;
}

export function TaskLog({
  items,
  admin = false,
  live = false,
  search = '',
}: {
  items: Task[];
  admin?: boolean;
  live?: boolean;
  search?: string;
}) {
  if (!items.length) return null;
  const columns = ['提交时间', ...(admin ? ['提交人'] : []), '任务', '下载器', '状态', '进度', '速率', '操作'];
  return (
    <LogTable label={live ? '活动任务' : admin ? '管理任务日志' : '下载记录'} columns={columns}>
      {items.map((task) => {
        const display = displayTaskRoute(task);
        const route = `${admin ? '/admin' : ''}/tasks/${task.id}${search}`;
        const rate =
          task.status === 'running' || task.routing?.leader_attempt_id
            ? display.speed_source === 'baidu_range_stream' && display.speed_bps != null
              ? `${formatRate(display.speed_bps)} 接收`
              : formatRate(display.speed_bps)
            : task.average_bps != null && task.status === 'ready'
              ? `${formatRate(task.average_bps)} 平均`
              : '—';
        return (
          <tr role="row" key={task.id}>
            <td role="cell" data-label="提交时间" className="log-time">
              <time dateTime={task.created_at}>
                {new Date(task.created_at).toLocaleString('zh-CN', { hour12: false })}
              </time>
            </td>
            {admin && (
              <td role="cell" data-label="提交人">
                {task.owner_id ? (
                  <Link to={`/admin/users/${task.owner_id}`}>{task.owner_name || task.owner_id}</Link>
                ) : (
                  '—'
                )}
              </td>
            )}
            <td role="cell" data-label="任务" className="log-title">
              <Link to={route}>{task.title || task.id.slice(0, 8)}</Link>
              <Savings value={task.comparison} />
            </td>
            <td role="cell" data-label="下载器">
              {display.downloader_id ? (engineNames[display.downloader_id] ?? display.downloader_id) : '待分配'}
              {task.routing && task.routing.active_count > 1 && (
                <small>
                  {task.routing.active_count} 路竞速{task.routing.leader_attempt_id && ' · 当前领先'}
                </small>
              )}
            </td>
            <td role="cell" data-label="状态">
              <span className={`task-state state-${task.status}`}>{taskState(task)}</span>
            </td>
            <td role="cell" data-label="进度" className="log-number">
              {task.status === 'running' && !display.total_bytes && !display.progress
                ? '大小未知'
                : `${Number(display.progress.toFixed(1))}%`}
              {display.total_bytes != null && (
                <small>
                  {formatBytes(display.received_bytes)} / {formatBytes(display.total_bytes)}
                </small>
              )}
            </td>
            <td role="cell" data-label="速率" className="log-number">
              {rate}
            </td>
            <td role="cell" data-label="操作" className="log-actions">
              {!admin && task.status === 'ready' && task.primary_file_id ? (
                <Retrieve id={task.primary_file_id} />
              ) : !admin && task.status === 'ready' ? (
                <Link className="button secondary" to={`/files?task_id=${encodeURIComponent(task.id)}`}>
                  选择文件
                </Link>
              ) : (
                <Link to={route}>{!admin && task.status === 'failed' ? '查看原因' : '详情'}</Link>
              )}
            </td>
          </tr>
        );
      })}
    </LogTable>
  );
}

export function SubmissionDetails({ submission }: { submission?: components['schemas']['TaskSubmission'] }) {
  if (!submission) return null;
  const kinds: Record<string, string> = {
    url: '下载链接',
    torrent_url: '种子链接',
    torrent_file: 'BT 种子文件',
    baidu_share: '百度分享链接',
    baidu_path: '百度网盘路径',
    baidu_file_id: '百度网盘文件 ID',
  };
  const original = submission.url ?? submission.path ?? submission.file_id ?? submission.name;
  const entries = Object.entries(submission.options ?? {});
  return (
    <section className="trend-panel submission-details">
      <h3>下载来源与提交参数</h3>
      <dl>
        <div>
          <dt>来源类型</dt>
          <dd>{kinds[submission.kind] ?? submission.kind}</dd>
        </div>
        {original && (
          <div>
            <dt>{submission.url ? '原始下载链接' : '来源'}</dt>
            <dd className="source-copy">
              <code>{original}</code>
              <CopySource value={original} />
            </dd>
          </div>
        )}
        {submission.source_private && (
          <div>
            <dt>原始来源</dt>
            <dd>仅提交人可查看</dd>
          </div>
        )}
        {submission.has_extraction_code && (
          <div>
            <dt>提取码</dt>
            <dd>已随任务提交</dd>
          </div>
        )}
        <div>
          <dt>下载器选择</dt>
          <dd>
            {submission.requested_backend
              ? (engineNames[submission.requested_backend] ?? submission.requested_backend)
              : '智能选择'}
          </dd>
        </div>
        {entries.length ? (
          entries.map(([name, value]) => (
            <div key={name}>
              <dt>
                <code>{name}</code>
              </dt>
              <dd>{String(value)}</dd>
            </div>
          ))
        ) : (
          <div>
            <dt>下载参数</dt>
            <dd>使用下载器默认值</dd>
          </div>
        )}
      </dl>
    </section>
  );
}

function CopySource({ value }: { value: string }) {
  const [message, setMessage] = useState('');
  return (
    <span>
      <button
        type="button"
        className="secondary"
        onClick={() =>
          void navigator.clipboard.writeText(value).then(
            () => setMessage('已复制'),
            () => setMessage('请手动复制'),
          )
        }
      >
        复制
      </button>
      {message && <span role="status"> {message}</span>}
    </span>
  );
}
