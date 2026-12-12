import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useEffect, useState, type FormEvent, type ReactNode } from 'react';
import { createPortal } from 'react-dom';
import { Link, Navigate, Route, Routes, useLocation, useNavigate } from 'react-router';
import { Workspace } from "../features/Workspace";
import { ApiError, api, readBuild, sessionExpiredEvent, type Issue, type Session } from '../api/client';

export function ErrorMessage({ error }: { error: unknown }) {
  if (!(error instanceof ApiError)) return <p role="alert">连接失败，请重试。</p>;
  return <IssueMessage issue={error.issue} status={error.status} />;
}

export function IssueMessage({ issue, status }: { issue: Issue; status?: number }) {
  return <p role="alert">
    {issue.code != null ? `错误码 ${String(issue.code)}` : status != null ? `HTTP ${status}` : '操作失败'}
    {issue.errno != null && ` · errno ${String(issue.errno)}`}
    {issue.http_status != null && ` · HTTP ${String(issue.http_status)}`}
    {issue.raw_message && <><br />{issue.raw_message}</>}
  </p>;
}

function safeReturn(raw: string | null) {
  if (!raw || !/^\/(tasks|files|archives|admin|account)(\/|\?|$)/.test(raw) || raw.includes('\\')) return '/tasks';
  return raw;
}

function Login() {
  const client = useQueryClient();
  const location = useLocation();
  const navigate = useNavigate();
  const target = safeReturn(new URLSearchParams(location.search).get('return'));
  const build = useQuery({ queryKey: ['build'], queryFn: ({ signal }) => readBuild(signal) });
  const methods = useQuery({ queryKey: ['auth-options'], queryFn: ({signal}) => api<{ oidc: boolean; local: boolean }>('/api/v1/auth/options',{signal}) });
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<unknown>();
  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (pending) return;
    const form = event.currentTarget;
    const values = new FormData(form);
    setPending(true);
    setError(undefined);
    try {
      const next = await api<Session>('/api/v1/session/local', { method: 'POST', body: JSON.stringify({ username: values.get('username'), password: values.get('password') }) });
      client.clear();
      client.setQueryData(['session'], next);
      navigate(target, { replace: true });
    } catch (problem) {
      setError(problem);
    } finally {
      const password = form.elements.namedItem('password');
      if (password instanceof HTMLInputElement) password.value = '';
      setPending(false);
    }
  }
  return (
    <section className="panel login-panel" aria-labelledby="title">
      <h1 id="title">登录荟下载</h1>
      {methods.data?.oidc && <a className="button company" href={`/auth/oidc/start?return=${encodeURIComponent(target)}`}>使用公司账号登录</a>}
      {methods.data?.local && <form onSubmit={submit}>
        <label>本地账号<input name="username" autoComplete="username" required /></label>
        <label>密码<input name="password" type="password" autoComplete="current-password" required /></label>
        <button type="submit" disabled={pending}>{pending ? '正在登录…' : '使用本地账号登录'}</button>
      </form>}
      {methods.isPending && <p>正在读取登录方式…</p>}
      {methods.isError && <ErrorMessage error={methods.error} />}
      {error != null && <ErrorMessage error={error} />}
      <p role="status">{build.isPending ? '正在连接服务…' : build.isError ? '暂时无法获取服务版本' : `版本 ${build.data.version}`}</p>
    </section>
  );
}

export function Protected({children}: {children: (session: Session) => ReactNode}) {
  const loc=useLocation();
  const current=useQuery({queryKey:['session'],queryFn:({signal}) => api<Session>('/api/v1/session',{signal})});
  if (current.isPending) return <p role="status">正在读取会话…</p>;
  if (current.error instanceof ApiError && current.error.status===401) return <Navigate to={`/login?return=${encodeURIComponent(loc.pathname+loc.search)}`} replace />;
  if (current.isError) return <ErrorMessage error={current.error} />;
  return children(current.data);
}

function TasksHome({session}: {session: Session}) {
  const client=useQueryClient();
  const navigate=useNavigate();
  const [error,setError]=useState<unknown>();
  async function logout() {
    try {
      await api('/api/v1/session',{method:'DELETE',headers:{'X-CSRF-Token':session.csrf}});
      client.clear();
      navigate('/login',{replace:true});
    } catch (problem) { setError(problem); }
  }
  const accountSlot=document.getElementById('header-account');
  const account=<aside className="account" aria-label="当前账号"><Link className="account-link" to="/account/tokens" aria-label="管理我的 API Token">{session.user.display_name}</Link><button onClick={logout}>退出登录</button></aside>;
  return <>{accountSlot?createPortal(account,accountSlot):account}{error != null && <ErrorMessage error={error} />}<Workspace key={session.user.id} session={session} /></>;
}

export function App() {
  const client = useQueryClient();
  const { pathname, search } = useLocation();
  const navigate = useNavigate();
  useEffect(() => {
    if (pathname === '/login') return;
    function returnToLogin() {
      client.clear();
      navigate(`/login?return=${encodeURIComponent(safeReturn(pathname + search))}`, { replace: true });
    }
    window.addEventListener(sessionExpiredEvent, returnToLogin);
    return () => window.removeEventListener(sessionExpiredEvent, returnToLogin);
  }, [client, navigate, pathname, search]);
  return <>
    <header><Link to="/"><i className="brand-mark" aria-hidden="true">↓</i>荟下载 <span>FetchLane</span></Link><div id="header-account" /></header>
    <main><Routes>
      <Route path="/" element={<Navigate to="/tasks" replace />} />
      <Route path="/login" element={<Login />} />
      {['/account/tokens','/tasks','/tasks/new','/tasks/:id','/files','/archives','/archives/:id','/admin','/admin/downloaders','/admin/queue','/admin/tasks/:id','/admin/storage','/admin/audit','/admin/users','/admin/users/:id'].map(path => <Route key={path} path={path} element={<Protected>{(session) => <TasksHome session={session} />}</Protected>} />)}
      <Route path="*" element={<section className="panel"><h1>页面未找到</h1><Link to="/login">返回登录</Link></section>} />
    </Routes></main>
  </>;
}
