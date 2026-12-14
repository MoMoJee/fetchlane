import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useEffect, useState, type FormEvent, type ReactNode } from 'react';
import { Brand, Courier, Icon } from './Artwork';
import { Link, NavLink, Navigate, Route, Routes, useLocation, useNavigate } from 'react-router';
import { Workspace } from '../features/Workspace';
import { ApiError, api, readBuild, sessionExpiredEvent, type Issue, type Session } from '../api/client';

export function ErrorMessage({ error }: { error: unknown }) {
  if (!(error instanceof ApiError)) return <p role="alert">连接失败，请重试。</p>;
  return <IssueMessage issue={error.issue} status={error.status} />;
}

export function IssueMessage({ issue, status }: { issue: Issue; status?: number }) {
  const help: Record<string, string> = {
    unauthenticated: '登录失败，请检查账号和密码。',
    login_rate_limit: '登录次数过多，请一分钟后再试。',
    invalid_source: '请检查下载链接或文件信息。',
    baidu_code_conflict: '链接与另外填写的提取码不一致，请核对后重试。',
    storage_quota: '空间不足，请删除不需要的文件或减少本次打包的文件。',
    archive_source_missing: '有文件已过期或被删除，请重新选择文件。',
    archive_input: '请为每个压缩包选择 1 至 200 个文件。',
    archive_capacity: '已有压缩包正在制作，请稍后再试。',
    file_busy: '正在读取或打包此文件，请稍后重试。',
    file_not_found: '文件已不可用，请刷新文件列表。',
    unsupported_source: '没有可用的下载器，请更换来源。',
    policy_bounds: '请检查配额、优先级和同时运行的任务数。',
  };
  const hint = help[String(issue.code)];
  return (
    <p role="alert">
      {typeof hint === 'string' && (
        <>
          <strong>{hint}</strong>
          <br />
        </>
      )}
      {issue.code != null ? `错误码 ${String(issue.code)}` : status != null ? `HTTP ${status}` : '操作失败'}
      {issue.errno != null && ` · errno ${String(issue.errno)}`}
      {issue.http_status != null && ` · HTTP ${String(issue.http_status)}`}
      {issue.hitcode != null && ` · hitcode ${String(issue.hitcode)}`}
      {issue.upstream_request_id != null && ` · 百度请求 ID ${String(issue.upstream_request_id)}`}
      {issue.raw_message && (
        <>
          <br />
          {issue.raw_message}
        </>
      )}
    </p>
  );
}

function safeReturn(raw: string | null) {
  if (!raw || !/^\/(tasks|files|archives|admin|account)(\/|\?|$)/.test(raw) || raw.includes('\\'))
    return '/tasks';
  return raw;
}

function Login() {
  const client = useQueryClient();
  const location = useLocation();
  const navigate = useNavigate();
  const target = safeReturn(new URLSearchParams(location.search).get('return'));
  const build = useQuery({ queryKey: ['build'], queryFn: ({ signal }) => readBuild(signal) });
  const methods = useQuery({
    queryKey: ['auth-options'],
    queryFn: ({ signal }) => api<{ oidc: boolean; local: boolean }>('/api/v1/auth/options', { signal }),
  });
  const [showPassword, setShowPassword] = useState(false);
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
      const next = await api<Session>('/api/v1/session/local', {
        method: 'POST',
        body: JSON.stringify({ username: values.get('username'), password: values.get('password') }),
      });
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
    <div className="login-wrap">
      <section className="login-panel" aria-labelledby="title">
        <div className="login-art">
          <Brand />
          <Courier />
        </div>
        <div className="login-form">
          <h1 id="title">登录荟下载</h1>
          {methods.data?.oidc && (
            <a className="button company" href={`/auth/oidc/start?return=${encodeURIComponent(target)}`}>
              使用公司账号登录
            </a>
          )}
          {methods.data?.local && methods.data.oidc && <div className="divider">或</div>}
          {methods.data?.local && (
            <form onSubmit={submit}>
              <label>
                本地账号
                <input name="username" autoComplete="username" required />
              </label>
              <div>
                <label htmlFor="password">密码</label>
                <div className="password">
                  <input
                    id="password"
                    name="password"
                    type={showPassword ? 'text' : 'password'}
                    autoComplete="current-password"
                    required
                  />
                  <button
                    type="button"
                    className="plain"
                    aria-controls="password"
                    onClick={() => setShowPassword(!showPassword)}
                  >
                    {showPassword ? '隐藏' : '显示'}
                  </button>
                </div>
              </div>
              <button type="submit" disabled={pending}>
                {pending ? '正在登录…' : '使用本地账号登录'}
              </button>
            </form>
          )}
          {methods.isPending && <p>正在读取登录方式…</p>}
          {methods.isError && <ErrorMessage error={methods.error} />}
          {error != null && <ErrorMessage error={error} />}
          {methods.data && !methods.data.local && !methods.data.oidc && (
            <p role="alert">没有可用的登录方式，请联系管理员。</p>
          )}
        </div>
      </section>
      <details className="about">
        <summary>关于荟下载</summary>
        <p role="status">
          {build.isPending
            ? '正在连接服务…'
            : build.isError
              ? '暂时无法获取服务版本'
              : `版本 ${build.data.version}`}
        </p>
      </details>
    </div>
  );
}

export function Protected({ children }: { children: (session: Session) => ReactNode }) {
  const loc = useLocation();
  const current = useQuery({
    queryKey: ['session'],
    queryFn: ({ signal }) => api<Session>('/api/v1/session', { signal }),
  });
  if (current.isPending) return <p role="status">正在读取会话…</p>;
  if (current.error instanceof ApiError && current.error.status === 401)
    return <Navigate to={`/login?return=${encodeURIComponent(loc.pathname + loc.search)}`} replace />;
  if (current.isError) return <ErrorMessage error={current.error} />;
  return children(current.data);
}

function TasksHome({ session }: { session: Session }) {
  const client = useQueryClient();
  const navigate = useNavigate();
  const [error, setError] = useState<unknown>();
  async function logout() {
    try {
      await api('/api/v1/session', { method: 'DELETE', headers: { 'X-CSRF-Token': session.csrf } });
      client.clear();
      navigate('/login', { replace: true });
    } catch (problem) {
      setError(problem);
    }
  }
  return (
    <>
      <header>
        <div className="topbar">
          <Link to="/tasks" className="home">
            <Brand />
          </Link>
          <nav aria-label="工作区">
            <NavLink to="/tasks">
              <Icon name="inbox" />
              下载任务
            </NavLink>
            <NavLink to="/files">
              <Icon name="folder" />
              我的文件
            </NavLink>
            <NavLink to="/archives">
              <Icon name="box" />
              打包记录
            </NavLink>
            {session.user.role === 'admin' && (
              <NavLink to="/admin">
                <Icon name="gear" />
                管理
              </NavLink>
            )}
          </nav>
          <aside className="account" aria-label="当前账号">
            <button
              aria-label={`账号菜单，${session.user.display_name}`}
              className="account-toggle"
              popoverTarget="account-menu"
            >
              <span>{session.user.display_name.slice(0, 1).toUpperCase()}</span>
              <strong>{session.user.display_name}</strong>
            </button>
            <div popover="auto" id="account-menu">
              <strong>{session.user.display_name}</strong>
              <Link
                to="/account/tokens"
                onClick={() => document.getElementById('account-menu')?.hidePopover()}
              >
                <Icon name="key" />
                我的 API Token
              </Link>
              <button className="plain" onClick={logout}>
                退出登录
              </button>
            </div>
          </aside>
        </div>
      </header>
      <main>
        {error != null && <ErrorMessage error={error} />}
        <Workspace key={session.user.id} session={session} />
      </main>
    </>
  );
}

export function App() {
  const client = useQueryClient();
  const { pathname, search } = useLocation();
  const navigate = useNavigate();
  useEffect(() => {
    document.documentElement.scrollTop = 0;
  }, [pathname]);
  useEffect(() => {
    if (pathname === '/login') return;
    function returnToLogin() {
      client.clear();
      navigate(`/login?return=${encodeURIComponent(safeReturn(pathname + search))}`, { replace: true });
    }
    window.addEventListener(sessionExpiredEvent, returnToLogin);
    return () => window.removeEventListener(sessionExpiredEvent, returnToLogin);
  }, [client, navigate, pathname, search]);
  return (
    <>
      <Routes>
        <Route path="/" element={<Navigate to="/tasks" replace />} />
        <Route path="/login" element={<Login />} />
        {[
          '/account/tokens',
          '/tasks',
          '/tasks/new',
          '/tasks/:id',
          '/files',
          '/archives',
          '/archives/:id',
          '/admin',
          '/admin/downloaders',
          '/admin/queue',
          '/admin/tasks/:id',
          '/admin/storage',
          '/admin/audit',
          '/admin/users',
          '/admin/users/:id',
        ].map((path) => (
          <Route
            key={path}
            path={path}
            element={<Protected>{(session) => <TasksHome session={session} />}</Protected>}
          />
        ))}
        <Route
          path="*"
          element={
            <section className="panel">
              <h1>页面未找到</h1>
              <Link to="/tasks">返回下载任务</Link>
            </section>
          }
        />
      </Routes>
    </>
  );
}
