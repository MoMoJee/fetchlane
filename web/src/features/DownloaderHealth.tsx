import { useRef, useState } from 'react';
import { useMutation, useQuery } from '@tanstack/react-query';
import { api, ApiError, type Session } from '../api/client';
import type { components } from '../api/generated';

type Schemas = components['schemas'];
const states: Record<string, string> = {
  valid: '会话有效',
  reauth_required: '需要重新登录',
  waiting_for_login: '等待首次登录',
  unknown: '无法确认',
  not_applicable: '未配置此路径',
  available: '可用',
  unavailable: '不可用',
  healthy: '可用',
  unhealthy: '不通',
  degraded: '部分候选不通',
  all_failed: '全部候选实测不通',
  switching: '切换中',
  draining: '等待在途任务退出',
  authorized: '正在切换并验证实际出口',
  succeeded: '已完成',
  restored: '切换失败，已恢复原出口',
  failed: '切换失败',
};
const reasons: Record<string, string> = {
  authenticated: '认证检查通过',
  signed_out: '供应商确认会话已退出',
  expired: '凭据已过期',
  authorization_rejected: '开放平台拒绝该授权',
  check_failed: '认证检查未返回可用结果',
  check_timeout: '认证检查超时',
  rate_limited: '供应商限制了检查频率',
  unverified: '响应缺少可确认的证据',
  not_configured: '未配置',
  not_sampled: '等待首个样本',
  not_verified: '未验证',
  sample_stale: '采样已过期',
  sample_mismatch: '目录与状态采样不同步',
  status_unavailable: '无法读取 ViewTurbo 状态',
  basic_readiness: '基本代理就绪检查通过',
  readiness_unavailable: '基本代理就绪检查未通过',
  ready: '代理端到端检查通过',
  starting: '等待首个样本',
  warming: '代理仍在验证',
  node_changed: '当前节点已变更，等待代理验证',
  waiting_for_login: '等待首次登录',
  reauthentication_required: 'ViewTurbo 确认会话失效',
  waiting_for_node: '等待节点初始化',
  cli_unavailable: 'ViewTurbo CLI 状态不可读',
  cli_requires_root: 'ViewTurbo CLI 缺少运行权限',
  configuration_unreadable: 'ViewTurbo 配置不可读',
  configuration_mismatch: 'ViewTurbo 代理配置不符',
  restoring_session: '正在恢复会话',
  restore_backoff: '等待下一次恢复',
  restore_failed: '会话恢复失败',
  node_operation_failed: '节点操作未确认可用出口，等待复探',
  proxy_probe_failed: '实际代理探测失败',
  proxy_probe_passed: '实际代理探测通过',
  all_candidates_failed: '每个配置候选均有实际失败证据',
  switch_in_progress: '已暂停向 Surge 派发新任务',
  proxy_verified: '已核对实际节点和代理',
  restored_previous_exit: '原出口已通过代理探测',
  exit_recovered: '当前出口已自行恢复',
  draining_attempts: '等待已派发的任务结束',
  verifying_exit: '等待实际节点和代理探测结果',
  drain_timeout: '等待在途任务退出超时',
  pool_observation: '候选池已确认全部不通，等待观测窗口结束',
  exit_changed: '排空期间实际节点已变化',
  operation_unconfirmed: '上游操作结果仍需对账，继续暂停派发',
  upstream_operation_failed: 'ViewTurbo 报告切换失败',
  switch_id_reused: '切换请求编号已被使用',
  node_not_selectable: '所选节点当前不可选',
  node_switch_unavailable: 'ViewTurbo 当前未开放切换',
};

function reasonLabel(reason: string) { return reasons[reason] ?? '无法确认具体原因'; }
function displayTime(time: string | null) { return time ? new Date(time).toLocaleString() : '暂无'; }

export function DownloaderSessionHealth({ id }: { id: 'baidu' | 'xunlei' }) {
  const query = useQuery({
    queryKey: ['downloader-health', id],
    queryFn: ({ signal }) => api<Schemas['BaiduSessionHealth'] | Schemas['XunleiSessionHealth']>(`/api/v1/admin/downloaders/${id}/health`, { signal }),
    refetchInterval: 15_000,
  });
  const health = query.isError ? undefined : query.data;
  const items = health && ('cli' in health
    ? [{ label: '官方 CLI', impact: '分享转存及 CLI 取件', reading: health.cli },
       { label: '开放平台', impact: '按路径或文件 ID 取件，以及并行分享的官方取件', reading: health.open_platform }]
    : [{ label: '迅雷账号', impact: '此实例的迅雷下载', reading: health.session }]);
  return (
    <section className="downloader-account" aria-label="会话巡检">
      <h3>会话巡检</h3>
      {query.isPending && <p role="status">正在读取巡检结果</p>}
      {query.isError && <p role="alert">暂时无法读取巡检结果。</p>}
      {items?.map(({ label, impact, reading }) => (
        <p key={label}>
          <strong>{label} · {states[reading.state]}</strong><br />
          {reading.state !== 'not_applicable' && <>{reasonLabel(reading.reason)} · {displayTime(reading.sampled_at)}<br />影响范围：{impact}</>}
        </p>
      ))}
    </section>
  );
}

const surgeHealthPath = '/api/v1/admin/downloaders/surge/health';
const surgeSwitchPath = '/api/v1/admin/downloaders/surge/node-switch';

export function SurgeDownloaderHealth({ session }: { session: Session }) {
  const query = useQuery({
    queryKey: ['downloader-health', 'surge'],
    queryFn: ({ signal }) => api<Schemas['SurgeAdminHealth']>(surgeHealthPath, { signal }),
    refetchInterval: 4_000,
  });
  const [nodeID, selectNode] = useState('');
  const request = useRef<{ id: string; node_id: string } | null>(null);
  const mutation = useMutation({
    mutationFn: (target: string) => {
      if (request.current?.node_id !== target) {
        const random = crypto.getRandomValues(new Uint8Array(16));
        request.current = { id: Array.from(random, (byte) => byte.toString(16).padStart(2, '0')).join(''), node_id: target };
      }
      return api<Schemas['SurgeNodeOperation']>(surgeSwitchPath, {
        method: 'POST',
        headers: { 'X-CSRF-Token': session.csrf },
        body: JSON.stringify(request.current),
      });
    },
    onSuccess: () => { request.current = null; selectNode(''); },
    onSettled: () => query.refetch(),
  });
  const health = query.isError ? undefined : query.data;
  const operation = health?.operation;
  const summary = health?.summary;
  const current = health?.nodes.find((node) => node.id === health.current_node_id);
  const candidates = health?.nodes.filter((node) => node.candidate && !node.active && node.health !== 'unhealthy') ?? [];
  const actualName = operation?.actual_node_id && (health?.nodes.find((node) => node.id === operation.actual_node_id)?.displayName
    || (operation.actual_node_id === health?.current_node_id ? health.current_node : '') || '名称未知');
  return (
    <section className="downloader-account" aria-label="ViewTurbo 节点与会话">
      <h3>ViewTurbo 节点与会话</h3>
      {query.isPending && <p role="status">正在读取代理状态</p>}
      {query.isError && <p role="alert">暂时无法查询 ViewTurbo 节点与会话。</p>}
      {summary && <>
        <dl className="downloader-account-fields">
          <div><dt>{summary.reason === 'sample_stale' ? '上次记录的节点' : '当前节点'}</dt><dd>{health.current_node || '无法确认'}{current?.region && ` · ${current.region}`}</dd></div>
          <div><dt>代理</dt><dd>{states[summary.proxy]}</dd></div>
          <div><dt>登录</dt><dd>{states[summary.session]}</dd></div>
          <div><dt>候选池</dt><dd>{states[summary.pool]}{summary.configured_candidates !== null && ` · ${summary.configured_candidates} 个配置候选`}</dd></div>
          <div><dt>状态采样</dt><dd>{displayTime(summary.sampled_at)}</dd></div>
          {health.session_checked_at && <div><dt>会话采样</dt><dd>{displayTime(health.session_checked_at)}</dd></div>}
        </dl>
        <p>{reasonLabel(summary.reason)}</p>
        {health.dispatch_paused && summary.pool !== 'switching' && <p role="status">Surge 仍暂停派发，等待核验恢复结果。</p>}
        {health.nodes.length > 0 && (
          <div className="log-scroll">
            <table className="log-table" aria-label="ViewTurbo 候选健康">
              <thead><tr><th>节点</th><th>地区</th><th>健康</th><th>最近核验</th><th>原因</th></tr></thead>
              <tbody>{health.nodes.map((node) => (
                <tr key={node.id}>
                  <td>{node.displayName || '名称未知'}{node.active && '（当前）'}</td>
                  <td>{node.region || '未知'}</td>
                  <td>{node.health === 'unknown' ? '未验证' : states[node.health]}</td>
                  <td>{displayTime(node.checkedAt)}</td>
                  <td>{reasonLabel(node.reason)}</td>
                </tr>
              ))}</tbody>
            </table>
          </div>
        )}
        {health.can_switch && candidates.length > 0 && (
          <form className="downloader-account-actions" onSubmit={(event) => { event.preventDefault(); mutation.mutate(nodeID); }}>
            <label>目标节点 <select value={nodeID} onChange={(event) => { selectNode(event.target.value); mutation.reset(); }} disabled={mutation.isPending}>
              <option value="">选择节点</option>
              {candidates.map((node) => <option key={node.id} value={node.id}>{[node.displayName, node.region].filter(Boolean).join(' · ') || '名称未知'}</option>)}
            </select></label>
            <button type="submit" className="secondary" disabled={mutation.isPending || !candidates.some((node) => node.id === nodeID)}>切换节点</button>
          </form>
        )}
        {!health.can_switch && summary.pool !== 'switching' && <p>当前无法从面板发起节点切换。</p>}
        {operation && <p role="status">{operation.mode === 'manual' ? '手动切换' : '故障恢复'} · {states[operation.state]} · {reasonLabel(operation.reason)}{actualName && ` · 实际节点 ${actualName}`}</p>}
      </>}
      {mutation.isPending && <p role="status">正在提交切换请求</p>}
      {mutation.isError && <p role="alert">{mutation.error instanceof ApiError && typeof mutation.error.issue.code === 'string' ? reasons[mutation.error.issue.code] ?? '暂时无法确认切换请求。' : '暂时无法确认切换请求。'}</p>}
    </section>
  );
}
