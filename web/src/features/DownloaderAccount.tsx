import { useMutation, useQuery } from '@tanstack/react-query';
import type { components } from '../api/generated';
import { api, type Session } from '../api/client';
import { engineNames } from './transfers';

type Account = components['schemas']['DownloaderAccount'];
type Action = components['schemas']['DownloaderAccountAction'];

const statuses: Record<Account['status'], string> = {
  authorized: '已授权',
  authorization_required: '需要授权',
  expired: '授权已过期',
  unverified: '无法确认授权',
  unavailable: '暂时无法查询',
  not_configured: '未配置',
  not_applicable: '无需第三方账号',
};
const memberships: Record<NonNullable<Account['membership']>, string> = {
  standard: '普通账号',
  vip: '会员',
  platinum: '白金会员',
  super: '超级会员',
};
const actions: Record<Action, string> = {
  reconnect: '重新连接',
  refresh_authorization: '更新授权',
};

export function DownloaderAccount({ id, session }: { id: string; session: Session }) {
  const name = engineNames[id] ?? id;
  const path = `/api/v1/admin/downloaders/${encodeURIComponent(id)}/account`;
  const query = useQuery({
    queryKey: ['downloader-account', id],
    queryFn: ({ signal }) => api<Account>(path, { signal }),
    gcTime: 0,
    refetchOnWindowFocus: false,
  });
  const operation = useMutation({
    mutationFn: (action: Action) => api<void>(`${path}/actions`, {
      method: 'POST',
      headers: { 'X-CSRF-Token': session.csrf },
      body: JSON.stringify({ action }),
    }),
    onSettled: () => query.refetch(),
  });
  const account = query.data;
  const busy = query.isFetching || operation.isPending;
  return (
    <section className="downloader-account" aria-label={`${name}后台账号`}>
      <h3>后台账号</h3>
      {query.isPending && <p role="status">正在查询账号</p>}
      {query.isError && <p role="alert">暂时无法查询账号。</p>}
      {account && !query.isError && (
        <dl className="downloader-account-fields">
          <div><dt>授权状态</dt><dd>{statuses[account.status]}</dd></div>
          {account.masked_identity && <div><dt>账号</dt><dd>{account.masked_identity}</dd></div>}
          {account.membership && <div><dt>会员</dt><dd>{memberships[account.membership]}</dd></div>}
          {account.membership_expires_at && <div><dt>会员到期</dt><dd>{new Date(account.membership_expires_at).toLocaleString()}</dd></div>}
        </dl>
      )}
      {(query.isError || account && !['not_applicable', 'not_configured'].includes(account.status)) && (
        <div className="downloader-account-actions">
          <button type="button" className="secondary" disabled={busy} onClick={() => { operation.reset(); void query.refetch(); }}>刷新状态</button>
          {account?.actions.map((action) => actions[action] && (
            <button type="button" className="secondary" key={action} disabled={busy} onClick={() => operation.mutate(action)}>{actions[action]}</button>
          ))}
        </div>
      )}
      {operation.isPending && <p role="status">正在{actions[operation.variables]}</p>}
      {operation.isSuccess && <p role="status">{actions[operation.variables]}成功。</p>}
      {operation.isError && <p role="alert">{actions[operation.variables]}失败。请重试。</p>}
    </section>
  );
}
