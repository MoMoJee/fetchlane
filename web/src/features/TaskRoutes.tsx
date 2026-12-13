import type { components } from '../api/generated';
import { engineNames, formatBytes, formatRate, stateNames } from './transfers';

const routeStates: Record<string, string> = {
  ...stateNames, waiting: '等待参赛', complete: '等待校验与发布', standby: '保留待接管',
  stopping: '正在停路', stopped: '已停路',
};
const reasons: Record<string, string> = {
  downloader_unavailable: '下载器暂不可用', downloader_capacity: '下载器满槽',
  platform_concurrency: '平台满槽', user_concurrency: '个人满槽',
  awaiting_reassessment: '等待下一次调度评估', race_admitted: '已分配竞速槽位',
  raid_mapping_unavailable: '下载器无法写入该暂存卷', smart_route_user_stop: '用户停止',
  surge_fault_stopping: '代理故障', submission_unavailable: '提交暂不可用',
  race_primary_failed: '原生作业失败', smart_route_rotate: '慢路让出槽位',
  native_failure: '原生作业失败',
};

type TaskMeterFields = Pick<components['schemas']['Task'],
  'downloader_id' | 'progress' | 'received_bytes' | 'total_bytes' | 'speed_bps' | 'speed_source' | 'routing'>;

export function displayTaskRoute<T extends TaskMeterFields>(task: T): T {
  const leader = task.routing?.candidates.find((route) =>
    route.attempt_id && route.attempt_id === task.routing?.leader_attempt_id);
  if (!leader) return task;
  const total = Number(leader.total_bytes);
  const received = Number(leader.received_bytes);
  return {
    ...task,
    downloader_id: leader.downloader_id,
    received_bytes: leader.received_bytes,
    total_bytes: leader.total_bytes,
    progress: total > 0 && Number.isFinite(received) ? Math.min(100, received * 100 / total) : 0,
    speed_bps: leader.speed_bps ?? leader.rate_5 ?? leader.rate_15,
    speed_source: undefined,
  };
}

export function TaskRoutes({ routing, busy, onStop }: {
  routing?: components['schemas']['TaskRouting'];
  busy?: boolean;
  onStop?: (attempt: string) => void;
}) {
  if (!routing?.candidates.length) return null;
  return (
    <section className="trend-panel" aria-label="下载路线">
      <h3>下载路线</h3>
      <p>{routing.cleanup_pending > 0 ? `${routing.cleanup_pending} 路待回收 · ` : routing.active_count > 0 && `${routing.active_count} 路进行中 · `}额外接收 {formatBytes(routing.extra_bytes)}</p>
      <ul>
        {routing.candidates.map((item) => {
          const winner = item.attempt_id && item.attempt_id === routing.winner_attempt_id;
          const leader = item.attempt_id && item.attempt_id === routing.leader_attempt_id;
          return (
            <li key={item.attempt_id || `waiting-${item.downloader_id}`}>
              <p>
                <strong>{engineNames[item.downloader_id] ?? item.downloader_id}</strong>
                {' · '}{winner ? '已交付' : routing.cleanup_pending && item.active ? '正在回收' : routeStates[item.status] ?? item.status}
                {leader && !winner && ' · 当前领先'}
                {item.primary === 1 && !winner && ' · 主路'}
                {item.node_id && ` · 节点 ${item.node_id}`}
              </p>
              {item.attempt_id && (
                <p>
                  {formatBytes(item.received_bytes)}{item.total_bytes && ` / ${formatBytes(item.total_bytes)}`}
                  {item.speed_bps != null && ` · ${formatRate(item.speed_bps)}`}
                  {item.eta_seconds != null && ` · 预计剩余 ${Math.ceil(item.eta_seconds)} 秒`}
                  {item.sample_time && ` · ${new Date(item.sample_time * 1000).toLocaleTimeString('zh-CN')} 采样`}
                </p>
              )}
              {item.reason && <p>{reasons[item.reason] ?? item.reason}</p>}
              {onStop && item.can_stop && item.attempt_id && (
                <button className="secondary danger" disabled={busy} onClick={() => onStop(item.attempt_id!)}>
                  停止这一路 · {engineNames[item.downloader_id] ?? item.downloader_id}
                </button>
              )}
            </li>
          );
        })}
      </ul>
    </section>
  );
}
