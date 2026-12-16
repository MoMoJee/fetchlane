import { FileLibrary, fileTime, loadLibrary, requestDownload, type FileItem } from './FileLibrary';
import { displayTaskRoute, TaskRoutes } from './TaskRoutes';
import { AdminOverview } from './AdminOverview';
import { DownloaderAccount } from './DownloaderAccount';
import { DownloaderSessionHealth, SurgeDownloaderHealth } from './DownloaderHealth';
import { Savings, SubmissionDetails, TaskLog, taskState } from './Logs';
import { Retrieve } from './Retrieve';
import { Gauge, OverviewCharts } from './Charts';
import { Icon, FileIcon, Empty, Courier } from '../app/Artwork';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useEffect, useRef, useState, type FormEvent } from 'react';
import { Link, NavLink, useLocation, useNavigate, useSearchParams } from 'react-router';
import type { components, operations } from '../api/generated';
import { ApiError, api, type Issue, type Session } from '../api/client';
import {
  AdminAudit,
  AdminStorage,
  AdminTaskDetail,
  OwnTokens,
  ResourceHistory,
  FailoverNotice,
  SlotForm,
  TokenScopes,
  type HostAlert,
  type Fields,
} from './Management';
import {
  stateNames,
  engineNames,
  identifyLink,
  encodeTorrent,
  formatBytes,
  downloadEntries,
  parsePastedSource,
} from './transfers';
import { metricLabels, metricValue } from './metrics-display';
import { ErrorMessage, IssueMessage } from '../app/App';

type Engine = components['schemas']['Downloader'];
type Parameter = components['schemas']['DownloaderParameter'];
const parameterNames: Record<string, string> = {
  split: '分片并发数',
  connections_per_server: '单服务器连接数',
  min_split_bytes: '最小分片字节数',
  max_download_bytes_per_second: '下载限速（0 为不限速）',
  connect_timeout_seconds: '连接超时（秒）',
  transfer_timeout_seconds: '传输超时（秒）',
  max_tries: '最大尝试次数',
  resume: '断点续传',
};
type Task = Omit<components['schemas']['Task'], 'error' | 'failover'> & {
  error?: Issue;
  failover?: components['schemas']['TaskFailover'] & { error?: Issue | null };
};
const waitingNames: Record<string, string> = {
  user_quota: '空间不足，请先删除不需要的文件。',
  platform_concurrency: '正在等待空闲下载位置',
  user_concurrency: '同时下载的任务已达上限',
  downloader_capacity: '正在等待下载器空闲',
  no_eligible_downloader: '暂无可用下载器',
  user_disabled: '账号已停用',
  downloader_unavailable: '下载器未就绪',
  surge_switch_in_progress: 'Surge 正在切换节点',
  surge_restore_pending: 'Surge 正在等待验证恢复结果',
  surge_fault_stopping: '正在停止并核对旧 Surge 作业',
  surge_login_required: 'Surge 正在等待管理员处理登录',
  surge_all_candidates_failed: 'Surge 的配置候选均不可用',
  surge_proxy_unavailable: 'Surge 代理未就绪',
  race_primary_failed: '等待另一条下载路径',
  failover_stopping: '正在切换下载器',
  failover_no_eligible_downloader: '没有其他可用下载器',
};
const sourceNames: Record<string, string> = {
  url: 'URL',
  baidu_path: '百度网盘路径',
  baidu_file_id: '百度网盘文件 ID',
  baidu_share: '百度分享链接',
};

export function Workspace({ session }: { session: Session }) {
  const { pathname, search } = useLocation();
  return (
    <div className="workspace">
      {' '}
      {pathname === '/tasks/new' ? (
        <NewTask session={session} />
      ) : pathname.startsWith('/tasks/') ? (
        <TaskDetail key={pathname} session={session} id={pathname.slice(7)} />
      ) : pathname === '/files' ? (
        <Files session={session} />
      ) : pathname.startsWith('/archives') ? (
        <Archives session={session} />
      ) : pathname === '/account/tokens' ? (
        <OwnTokens session={session} />
      ) : pathname.startsWith('/admin') ? (
        <Admin key={pathname + search} session={session} />
      ) : (
        <TaskList session={session} />
      )}
    </div>
  );
}

function NewTask({ session, onCreated }: { session: Session; onCreated?: () => void }) {
  const quick = !!onCreated;
  const [instant, setInstant] = useState(() => sessionStorage.getItem('fetchlane.instant') !== 'off');
  const navigate = useNavigate();
  const capabilities = useQuery({
    queryKey: ['downloaders'],
    queryFn: ({ signal }) => api<{ items: Engine[] }>('/api/v1/downloaders', { signal }),
  });
  const [kind, setKind] = useState('url');
  const [engine, setEngine] = useState('');
  const [source, setSource] = useState('');
  const [torrent, setTorrent] = useState<File>();
  const [extraction, setExtraction] = useState('');
  const [created, setCreated] = useState<Task[]>([]);
  const [batchErrors, setBatchErrors] = useState<{ line: number; error: unknown }[]>([]);
  const batchKeys = useRef(new Map<string, string>());
  const busy = useRef(false);
  const client = useQueryClient();
  const fileInput = useRef<HTMLInputElement>(null);
  const [settings, setSettings] = useState<Record<string, string>>({});
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<unknown>();
  const previous = useRef({ encoded: '', key: '' });
  const engines = capabilities.data?.items ?? [];
  function sourceType(value: string, file?: File) {
    if (file) return { kind: 'torrent_file', scheme: 'torrent_file' };
    return kind === 'url' ? identifyLink(parsePastedSource(value).value) : { kind, scheme: kind };
  }
  function available(type: { kind: string; scheme: string }) {
    return engines.filter(
      (item) =>
        item.available &&
        item.source_kinds.includes(type.kind) &&
        (!type.scheme || item.protocols.includes(type.scheme)),
    );
  }
  const entries = quick ? downloadEntries(source) : [];
  const type = sourceType(entries[0]?.input ?? source.trim(), torrent);
  function changeSource(value: string) {
    setCreated([]);
    setBatchErrors([]);
    if (!value.trim()) batchKeys.current.clear();
    setError(undefined);
    setSource(value);
    const next = sourceType((quick ? downloadEntries(value)[0]?.input : undefined) ?? value.trim());
    if (next.kind !== type.kind) setSettings({});
    if (next.scheme && !available(next).some((item) => item.id === engine) && engine) {
      setEngine('');
      setSettings({});
    }
    if (next.kind !== 'baidu_share') setExtraction('');
  }

  const validFile =
    !torrent ||
    (torrent.name.toLowerCase().endsWith('.torrent') && torrent.size > 0 && torrent.size <= 2 * 1024 * 1024);
  const active = available(type);
  const uploadSupported = available({ kind: 'torrent_file', scheme: 'torrent_file' }).length > 0;
  const value = source.trim();
  const invalid =
    kind === 'baidu_path' && value && !value.startsWith('/')
      ? '网盘路径应以 / 开头。'
      : kind === 'baidu_file_id' && value && !/^[1-9]\d{0,29}$/.test(value)
        ? '请输入有效的数字文件 ID。'
        : kind === 'baidu_share' && value && !/^https?:\/\/[^/\s]+/i.test(value)
          ? '请输入完整的百度分享链接。'
          : '';

  const selected = engine ? active.filter((item) => item.id === engine) : active;
  const parameters = Array.from(
    new Map(selected.flatMap((item) => item.parameters.map((p) => [p.name, p] as const))).values(),
  );
  const explicit = Object.entries(settings).filter(([, value]) => value !== '');
  function fits(parameter: Parameter, value: string) {
    if (parameter.type === 'boolean') return value === 'true' || value === 'false';
    if (parameter.type === 'sha256') return /^[\da-f]{64}$/i.test(value);
    const number = Number(value);
    return (
      /^-?\d+$/.test(value) &&
      Number.isSafeInteger(number) &&
      number >= (parameter.minimum ?? -Infinity) &&
      number <= (parameter.maximum ?? Infinity)
    );
  }
  const eligible = selected.filter((item) =>
    explicit.every(([name, value]) => {
      const param = item.parameters.find((p) => p.name === name);
      return param !== undefined && fits(param, value);
    }),
  );
  async function submitValue(value: string, file?: File) {
    if (busy.current || invalid || !validFile || (!value && !file)) return;
    const link = sourceType(value, file);
    if (!link.scheme || (quick ? !available(link).length : !eligible.length)) return;
    const parsed = link.kind === 'baidu_share' ? parsePastedSource(value) : { value, code: '' };
    if (extraction.trim() && parsed.code && extraction.trim() !== parsed.code) {
      setError(new ApiError(422, { code: 'baidu_code_conflict' }));
      return;
    }
    const field = link.kind === 'baidu_path' ? 'path' : link.kind === 'baidu_file_id' ? 'file_id' : 'url';
    const options = Object.fromEntries(
      explicit.map(([name, text]) => {
        const type = parameters.find((p) => p.name === name)?.type;
        if (type === 'boolean') return [name, text === 'true'];
        if (type === 'sha256') return [name, text];
        return [name, Number(text)];
      }),
    );
    busy.current = true;
    setPending(true);
    setError(undefined);
    try {
      const taskSource = file
        ? { kind: 'torrent_file', name: file.name, torrent: await encodeTorrent(file) }
        : {
            kind: link.kind,
            [field]: parsed.value,
            ...(link.kind === 'baidu_share' && (extraction.trim() || parsed.code)
              ? { extraction_code: extraction.trim() || parsed.code }
              : {}),
          };
      const encoded = JSON.stringify({
        ...(explicit.length ? { options } : {}),
        source: taskSource,
        selection: engine ? { mode: 'manual', downloader_id: engine } : { mode: 'smart' },
      });
      if (previous.current.encoded !== encoded || !previous.current.key)
        previous.current = { encoded, key: crypto.randomUUID() };
      const task = await api<Task>('/api/v1/tasks', {
        method: 'POST',
        headers: { 'X-CSRF-Token': session.csrf, 'Idempotency-Key': previous.current.key },
        body: encoded,
      });
      previous.current.key = '';
      void client.invalidateQueries({ queryKey: ['tasks'] });
      if (onCreated) {
        onCreated();
        setCreated([task]);
        setSource('');
        setTorrent(undefined);
        setExtraction('');
      } else navigate(`/tasks/${task.id}`);
    } catch (problem) {
      setError(problem);
    } finally {
      busy.current = false;
      setPending(false);
    }
  }
  async function submitBatch(text: string) {
    if (busy.current || !onCreated || !capabilities.isSuccess) return;
    const lines = downloadEntries(text);
    if (!lines.length || lines.length > 50) return;
    const added: Task[] = [];
    const failed: { input: string; line: number; error: unknown }[] = [];
    const seen = new Set<string>();
    const failedKeys = new Map<string, string>();
    busy.current = true;
    setPending(true);
    setCreated([]);
    setBatchErrors([]);
    setError(undefined);
    try {
      for (const line of lines) {
        const parsed = parsePastedSource(line.input);
        const type = identifyLink(parsed.value);
        if (!type.scheme || !available(type).length) {
          failed.push({
            ...line,
            error: new ApiError(422, { code: type.scheme ? 'unsupported_source' : 'invalid_source' }),
          });
          continue;
        }
        const code =
          type.kind === 'baidu_share' ? parsed.code || (lines.length === 1 ? extraction.trim() : '') : '';
        if (parsed.code && lines.length === 1 && extraction.trim() && extraction.trim() !== parsed.code) {
          failed.push({ ...line, error: new ApiError(422, { code: 'baidu_code_conflict' }) });
          continue;
        }
        const body = JSON.stringify({
          source: { kind: type.kind, url: parsed.value, ...(code ? { extraction_code: code } : {}) },
          selection: { mode: 'smart' },
        });
        if (seen.has(body)) continue;
        seen.add(body);
        const key = batchKeys.current.get(body) ?? crypto.randomUUID();
        try {
          added.push(
            await api<Task>('/api/v1/tasks', {
              method: 'POST',
              headers: { 'X-CSRF-Token': session.csrf, 'Idempotency-Key': key },
              body,
            }),
          );
        } catch (error) {
          failedKeys.set(body, key);
          failed.push({ ...line, error });
        }
      }
      batchKeys.current = failedKeys;
      setSource(failed.map((line) => line.input).join('\n'));
      setBatchErrors(failed);
      setCreated(added);
      if (added.length) {
        onCreated();
        void client.invalidateQueries({ queryKey: ['tasks'] });
      }
      if (!failed.length) setExtraction('');
    } finally {
      busy.current = false;
      setPending(false);
    }
  }
  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (quick && !torrent) void submitBatch(source);
    else void submitValue(source.trim(), torrent);
  }
  const info = (
    <>
      <ProtocolHints engines={engines} />
      <ul className="engine-strip" aria-label="下载器状态">
        {engines.map((item) => (
          <li key={item.id}>
            {engineNames[item.id] ?? item.id} · {item.available ? '可用' : '暂不可用'}
          </li>
        ))}
      </ul>
    </>
  );
  return (
    <section className={quick ? 'composer' : 'panel composer-full'} aria-label="提交下载">
      {!quick && (
        <>
          <Link className="back" to="/tasks">
            返回下载任务
          </Link>
          <h1>
            <Icon name="sliders" />
            高级下载
          </h1>
          <p>不确定怎么选？保留自动识别和智能选择，填入链接即可开始下载。</p>
        </>
      )}
      <form onSubmit={submit}>
        {!quick && (
          <label>
            来源类型
            <select
              disabled={pending}
              value={kind}
              onChange={(e) => {
                setKind(e.target.value);
                setEngine('');
                changeSource('');
                setExtraction('');
                setTorrent(undefined);
                setSettings({});
              }}
            >
              {Object.entries(sourceNames)
                .filter(([id]) => id === 'url' || engines.some((item) => item.source_kinds.includes(id)))
                .map(([id, label]) => (
                  <option key={id} value={id}>
                    {id === 'url' ? '自动识别链接' : label}
                  </option>
                ))}
            </select>
          </label>
        )}
        <div className="compose-row">
          {!torrent ? (
            <label className="source">
              <span className={quick ? 'sr-only' : ''}>{quick ? '下载链接' : sourceNames[kind]}</span>
              <span className="link-field">
                <Icon name="link" />
                {quick ? (
                  <textarea
                    name="source"
                    id="source"
                    aria-label="下载链接"
                    rows={3}
                    autoComplete="off"
                    spellCheck={false}
                    placeholder="粘贴下载链接，多条链接请每行放一条"
                    value={source}
                    disabled={pending}
                    onChange={(e) => changeSource(e.target.value)}
                    onPaste={(e) => {
                      const value = e.clipboardData.getData('text').trim();
                      const pasted = downloadEntries(value);
                      const link = sourceType(pasted[0]?.input ?? '');
                      if (
                        !instant ||
                        pending ||
                        source.trim() ||
                        pasted.length !== 1 ||
                        !link.scheme ||
                        link.kind === 'baidu_share' ||
                        !available(link).length
                      )
                        return;
                      e.preventDefault();
                      changeSource(value);
                      void submitBatch(value);
                    }}
                  />
                ) : (
                  <input
                    name="source"
                    id="source"
                    autoComplete="off"
                    value={source}
                    disabled={pending}
                    placeholder={kind === 'url' ? '输入下载链接' : `输入${sourceNames[kind]}`}
                    onChange={(e) => changeSource(e.target.value)}
                  />
                )}
              </span>
            </label>
          ) : (
            <div className="selected-file">
              <Icon name="file" />
              {torrent.name}
              <button
                type="button"
                className="plain"
                disabled={pending}
                onClick={() => setTorrent(undefined)}
              >
                移除种子
              </button>
            </div>
          )}
          {quick && (
            <button
              className="start"
              disabled={
                pending ||
                !capabilities.isSuccess ||
                !validFile ||
                (torrent ? eligible.length === 0 : entries.length === 0 || entries.length > 50)
              }
            >
              {pending ? '正在提交…' : '开始下载'}
            </button>
          )}
        </div>
        <div className="compose-tools">
          <input
            ref={fileInput}
            tabIndex={-1}
            hidden
            type="file"
            accept=".torrent,application/x-bittorrent"
            onChange={(e) => {
              const file = e.target.files?.[0];
              if (!file) return;
              setTorrent(file);
              e.target.value = '';
              changeSource('');
              setKind('url');
              setEngine('');
              setSettings({});
            }}
          />
          {uploadSupported && !torrent && (
            <button
              type="button"
              className="plain"
              disabled={pending}
              onClick={() => fileInput.current?.click()}
            >
              <Icon name="upload" />
              上传 BT 种子
            </button>
          )}
          {quick && (
            <>
              <Link to="/tasks/new">
                <Icon name="sliders" />
                高级下载
              </Link>
              <label className="instant">
                <input
                  type="checkbox"
                  checked={instant}
                  onChange={(e) => {
                    setInstant(e.target.checked);
                    sessionStorage.setItem('fetchlane.instant', e.target.checked ? 'on' : 'off');
                  }}
                />
                粘贴即下载
              </label>
              <details>
                <summary>支持的链接</summary>
                {info}
              </details>
            </>
          )}
        </div>
        {quick && entries.length > 50 && <p role="alert">一次可提交 50 条链接，请分批添加。</p>}
        {quick && entries.length > 1 && entries.length <= 50 && <p role="status">{entries.length} 条链接</p>}
        {!validFile && <p role="alert">请选择非空且不超过 2 MiB 的 .torrent 文件。</p>}
        {invalid && <p role="alert">{invalid}</p>}
        {type.kind === 'baidu_share' &&
          active.length > 0 &&
          (!quick || entries.length === 1) &&
          (extraction.trim() ||
            (!parsePastedSource(entries[0]?.input ?? source).code && !/[?&]pwd=[^&#\s]+/i.test(source))) && (
            <label>
              提取码（选填）
              <input
                name="code"
                maxLength={32}
                autoComplete="off"
                value={extraction}
                onChange={(e) => setExtraction(e.target.value)}
              />
            </label>
          )}
        {!quick && (
          <label>
            下载器
            <select
              disabled={pending}
              value={engine}
              onChange={(e) => {
                setEngine(e.target.value);
                setSettings({});
              }}
            >
              <option value="">智能选择</option>
              {active.map((item) => (
                <option value={item.id} key={item.id}>
                  {engineNames[item.id] ?? item.id}
                </option>
              ))}
            </select>
          </label>
        )}
        {capabilities.isPending && <p role="status">正在读取下载器…</p>}
        {!quick &&
          capabilities.isSuccess &&
          (source.trim() && !type.scheme ? (
            <p role="alert">请输入完整的下载链接，例如 https://example.com/file.zip。</p>
          ) : (
            active.length === 0 &&
            (source || torrent || kind !== 'url' || !engines.some((item) => item.available)) && (
              <p role="alert">暂无可用下载器，请更换来源或稍后重试。</p>
            )
          ))}
        {!quick && parameters.length > 0 && (
          <fieldset>
            <legend>可选下载参数</legend>
            {parameters.map((p) => (
              <label key={p.name}>
                {parameterNames[p.name] ?? p.label}
                {p.type === 'boolean' ? (
                  <select
                    value={settings[p.name] ?? ''}
                    onChange={(e) => setSettings({ ...settings, [p.name]: e.target.value })}
                  >
                    <option value="">使用默认值</option>
                    <option value="true">启用</option>
                    <option value="false">关闭</option>
                  </select>
                ) : (
                  <input
                    type={p.type === 'sha256' ? 'text' : 'number'}
                    maxLength={p.type === 'sha256' ? 64 : undefined}
                    step={p.type === 'sha256' ? undefined : '1'}
                    min={p.minimum}
                    max={p.maximum}
                    value={settings[p.name] ?? ''}
                    placeholder="使用默认值"
                    onChange={(e) => setSettings({ ...settings, [p.name]: e.target.value })}
                  />
                )}
              </label>
            ))}
          </fieldset>
        )}
        {explicit.length > 0 && eligible.length === 0 && (
          <p role="alert">当前协议与参数组合没有可用下载器。</p>
        )}
        {!engine && explicit.length > 0 && eligible.length > 0 && (
          <p>可用下载器 · {eligible.map((item) => engineNames[item.id] ?? item.id).join('、')}</p>
        )}
        {!quick && (
          <>
            <button
              disabled={
                pending ||
                !!invalid ||
                !validFile ||
                (!source.trim() && !torrent) ||
                !type.scheme ||
                eligible.length === 0
              }
            >
              {pending ? '正在提交…' : '开始下载'}
            </button>
            {info}
          </>
        )}
      </form>
      {capabilities.isError && <ErrorMessage error={capabilities.error} />}{' '}
      {error != null && <ErrorMessage error={error} />}
      {created.length > 0 && (
        <p role="status">
          已添加 {created.length} 项下载，关掉此页也会继续下载。
          {created.length === 1 && (
            <>
              {' '}
              · <Link to={`/tasks/${created[0].id}`}>查看进度</Link>
            </>
          )}
        </p>
      )}
      {batchErrors.length > 0 && (
        <section className="batch-errors" aria-label="未提交的链接">
          <strong>{batchErrors.length} 条未提交，已保留在输入框</strong>
          <ul>
            {batchErrors.map(({ line, error }) => (
              <li key={line}>
                第 {line} 行 <ErrorMessage error={error} />
              </li>
            ))}
          </ul>
        </section>
      )}
    </section>
  );
}

function ProtocolHints({ engines }: { engines: Engine[] }) {
  const protocols = new Set(engines.filter((item) => item.available).flatMap((item) => item.protocols));
  const labels: [string[], string][] = [
    [['http', 'https'], 'HTTP(S)'],
    [['ftp'], 'FTP'],
    [['sftp'], 'SFTP'],
    [['magnet'], '磁力'],
    [['torrent_url', 'torrent_file'], 'BT 种子'],
    [['thunder'], '迅雷链接'],
    [['ed2k'], '电驴'],
  ];
  const supported = labels
    .filter(([names]) => names.some((name) => protocols.has(name)))
    .map(([, label]) => label);
  return supported.length > 0 ? <p className="protocol-line">当前支持 {supported.join(' · ')}</p> : null;
}

function TaskMeter({ task }: { task: Task }) {
  const unknown = task.status === 'running' && !Number(task.total_bytes) && !task.progress;
  return (
    <div className="task-meter">
      <div className="meter-line">
        <progress aria-label="下载进度" value={unknown ? undefined : task.progress} max="100" />
        <strong>{unknown ? '大小未知' : `${Number(task.progress.toFixed(1))}%`}</strong>
      </div>
      <div className="task-facts">
        <span>
          {task.speed_source === 'baidu_range_stream' && '已验证 '}
          {formatBytes(task.received_bytes)}
          {task.total_bytes && ` / ${formatBytes(task.total_bytes)}`}
          {task.downloader_id === 'xunlei' &&
            task.status !== 'ready' &&
            task.total_bytes &&
            task.received_bytes &&
            '（估算）'}
        </span>
        {task.status === 'running' && (
          <span>
            {task.speed_source === 'baidu_range_stream' ? '正文接收速率' : '实时速率'}{' '}
            {task.speed_bps != null ? `${formatBytes(task.speed_bps)}/s` : '未提供'}
          </span>
        )}
        {task.status === 'ready' && (
          <span>平均速率 {task.average_bps != null ? `${formatBytes(task.average_bps)}/s` : '未提供'}</span>
        )}
      </div>
    </div>
  );
}

function Storage() {
  const quota = useQuery({
    queryKey: ['quota'],
    queryFn: ({ signal }) =>
      api<{ remaining_bytes: string; quota_bytes: string }>('/api/v1/quota', { signal }),
    refetchInterval: 30000,
  });
  if (quota.isError) return <ErrorMessage error={quota.error} />;
  if (!quota.data) return null;
  const total = Number(quota.data.quota_bytes),
    remaining = Number(quota.data.remaining_bytes);
  return (
    <div className="quota">
      <Icon name="drive" />
      个人剩余额度 {formatBytes(remaining)} / {formatBytes(total)}
      {total > 0 && <progress aria-label="个人剩余额度" max={total} value={remaining} />}
    </div>
  );
}

function TaskList({ session }: { session: Session }) {
  const [params, setParams] = useSearchParams();
  const status = params.get('status') ?? '';
  const downloader = params.get('downloader_id') ?? '';
  const downloaders = useQuery({
    queryKey: ['downloaders'],
    queryFn: ({ signal }) => api<{ items: Engine[] }>('/api/v1/downloaders', { signal }),
  });
  const cursor = params.get('cursor') ?? '';
  const query = useQuery({
    queryKey: ['tasks', cursor, status, downloader],
    queryFn: ({ signal }) =>
      api<{ items: Task[]; next_cursor: string }>(
        `/api/v1/tasks?${new URLSearchParams({ cursor, status, downloader_id: downloader })}`,
        { signal },
      ),
    refetchInterval: 2000,
  });
  const common = ['', 'running', 'queued', 'ready', 'failed'];
  function filter(value: string, engine = downloader) {
    setParams({ ...(value ? { status: value } : {}), ...(engine ? { downloader_id: engine } : {}) });
  }
  return (
    <>
      <section className="download-hero">
        <div>
          <h1>下载任务</h1>
          <ol className="download-steps" aria-label="下载步骤">
            <li>粘贴链接</li><li>等待任务完成</li><li>在<Link to="/files">「我的文件」</Link>保存到本机</li>
          </ol>
          <NewTask
            session={session}
            onCreated={() => {
              if (status || cursor || downloader) setParams({});
            }}
          />
        </div>
        <Courier />
      </section>
      <section className="panel wide tasks" aria-label="任务列表">
        <div className="list-heading">
          <h2>下载记录</h2>
          <Storage />
        </div>
        <div className="filters" role="group" aria-label="任务状态">
          {common.map((value) => (
            <button
              className="plain"
              key={value}
              aria-pressed={status === value}
              onClick={() => filter(value)}
            >
              {stateNames[value] ?? '全部'}
            </button>
          ))}
          <select
            aria-label="更多状态"
            value={common.includes(status) ? '' : status}
            onChange={(e) => filter(e.target.value)}
          >
            <option value="">更多状态</option>
            {Object.entries(stateNames)
              .filter(([id]) => !common.includes(id))
              .map(([id, label]) => (
                <option key={id} value={id}>
                  {label}
                </option>
              ))}
          </select>
          <select
            aria-label="按下载器筛选"
            value={downloader}
            onChange={(e) => filter(status, e.target.value)}
          >
            <option value="">全部下载器</option>
            {downloaders.data?.items.map((d) => (
              <option key={d.id} value={d.id}>
                {engineNames[d.id] ?? d.id}
              </option>
            ))}
          </select>
          <button
            className="plain refresh"
            aria-label="刷新任务"
            title="刷新任务"
            onClick={() => void query.refetch()}
          >
            <Icon name="refresh" />
          </button>
        </div>
        {query.isPending && <p role="status">正在读取任务…</p>}
        {query.isError && <ErrorMessage error={query.error} />}
        {query.data?.items.length === 0 &&
          (status || cursor || downloader ? (
            <Empty icon="search" title="没有符合条件的任务">
              <button className="plain" onClick={() => filter('', '')}>
                查看全部任务
              </button>
            </Empty>
          ) : (
            <Empty icon="inbox" title="还没有下载任务">
              <button className="plain" onClick={() => document.getElementById('source')?.focus()}>
                输入第一个下载链接
              </button>
            </Empty>
          ))}
        <TaskLog items={query.data?.items ?? []} search={params.size ? '?' + params.toString() : ''} />
        <div className="actions">
          {cursor && (
            <button className="secondary" onClick={() => filter(status)}>
              返回第一页
            </button>
          )}
          {query.data?.next_cursor && (
            <button
              className="secondary"
              onClick={() => setParams({ status, downloader_id: downloader, cursor: query.data.next_cursor })}
            >
              下一页
            </button>
          )}
        </div>
      </section>
    </>
  );
}

function TaskDetail({ session, id }: { session: Session; id: string }) {
  const { search } = useLocation();
  const client = useQueryClient();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();
  const retryKey = useRef('');
  const task = useQuery({
    queryKey: ['task', id],
    queryFn: ({ signal }) =>
      api<Task & { submission?: components['schemas']['TaskSubmission'] }>(`/api/v1/tasks/${id}`, { signal }),
    refetchInterval: (query) =>
      ['ready', 'failed', 'cancelled'].includes(query.state.data?.status ?? '') &&
      !query.state.data?.routing?.candidates.some((route) => route.active === 1) ? false : 2000,
  });
  async function mutate(op: 'cancel' | 'retry', attempt?: string) {
    if (busy) return;
    setBusy(true);
    setError(undefined);
    const headers: Record<string, string> = { 'X-CSRF-Token': session.csrf };
    if (op === 'retry') {
      retryKey.current ||= crypto.randomUUID();
      headers['Idempotency-Key'] = retryKey.current;
    }
    try {
      const result = await api<Task>(`/api/v1/tasks/${id}/${attempt ? `routes/${encodeURIComponent(attempt)}/cancel` : op}`, { method: 'POST', headers });
      retryKey.current = '';
      client.setQueryData<Task>(['task', id], (previous) => ({ ...previous, ...result }));
      void client.invalidateQueries({ queryKey: ['tasks'] });
    } catch (problem) {
      setError(problem);
    } finally {
      setBusy(false);
    }
  }
  const t = task.data;
  const meter = t && displayTaskRoute(t);
  const canCancel =
    t &&
    (['queued', 'dispatching', 'running', 'reconciling', 'finalizing'].includes(t.status) ||
      (t.status === 'cancel_requested' && ['failover_stopping', 'smart_route_rotate', 'smart_route_user_stop', 'surge_fault_stopping'].includes(t.queue_reason ?? '')));
  return (
    <section className="panel">
      <Link className="back" to={{ pathname: '/tasks', search }}>
        返回下载任务
      </Link>
      <h1>
        <Icon name="inbox" />
        任务详情
      </h1>
      {task.isPending && <p>正在读取任务…</p>}
      {task.isError && <ErrorMessage error={task.error} />}
      {t && meter && (
        <>
          <h2 className="file-title">
            <FileIcon name={t.title ?? ''} />
            {t.title || t.id}
          </h2>
          <p>
            <span className={`task-state state-${t.status}`}>
              {taskState(t)}
            </span>{' '}
            {engineNames[meter.downloader_id ?? ''] ?? meter.downloader_id}
            {t.routing?.active_count && t.routing.active_count > 1 && t.routing.leader_attempt_id ? ' · 当前领先' : ''}
          </p>
          <TaskMeter task={meter} />
          {t.status === 'ready' ? (
            <div className="actions">
              {t.primary_file_id && <Retrieve id={t.primary_file_id} primary />}
              <Link className={t.primary_file_id ? '' : 'button'} to={`/files?task_id=${encodeURIComponent(id)}`}>
                {t.primary_file_id ? '查看文件' : '选择文件下载'}
              </Link>
            </div>
          ) : ['cancelled', 'failed'].includes(t.status) ? (
            <button disabled={busy} onClick={() => void mutate('retry')}>
              重试
            </button>
          ) : (
            canCancel && (
              <button disabled={busy} className="secondary danger" onClick={() => void mutate('cancel')}>
                取消下载
              </button>
            )
          )}
          <Savings value={t.comparison} detail />
          {!!t.reclaimed_files && <p>存储空间紧张，已提前清理 {t.reclaimed_files} 个完整取回的文件。</p>}
          <TaskRoutes routing={t.routing} busy={busy} onStop={(attempt) => void mutate('cancel', attempt)} />

          {t.queue_reason && <p>{waitingNames[t.queue_reason] ?? '正在等待调度'}</p>}
          {t.error && <IssueMessage issue={t.error} />}
          <FailoverNotice failover={t.failover} />
          <SubmissionDetails submission={t.submission} />
        </>
      )}
      {error != null && <ErrorMessage error={error} />}
    </section>
  );
}

function Files({ session }: { session: Session }) {
  const [search] = useSearchParams();
  return (
    <FileList key={search.get('task_id') ?? ''} session={session} taskID={search.get('task_id') ?? ''} />
  );
}

function FileList({ session, taskID }: { session: Session; taskID: string }) {
  const client = useQueryClient();
  const selectionKey = ['file-selection', session.user.id, taskID];
  const [selected, setSelected] = useState<string[]>(() => client.getQueryData<string[]>(selectionKey) ?? []);
  function setIDs(next: string[]) {
    setSelected(next);
    client.setQueryData(selectionKey, next);
  }
  const [error, setError] = useState<unknown>();
  const [busy, setBusy] = useState(false);
  const submission = useRef({ body: '', key: '', inFlight: false });
  const navigate = useNavigate();
  const archives = useQuery({
    queryKey: ['archives', undefined],
    queryFn: ({ signal }) => api<{ items: Archive[] }>('/api/v1/archives', { signal }),
    refetchInterval: 5000,
  });
  const activeArchive = archives.data?.items.find((a) => ['queued', 'running'].includes(a.status));
  const [removing, setRemoving] = useState<FileItem>();
  async function remove(file: FileItem) {
    if (busy) return;
    setBusy(true);
    setError(undefined);
    try {
      await api(`/api/v1/files/${file.id}`, { method: 'DELETE', headers: { 'X-CSRF-Token': session.csrf } });
      setIDs(selected.filter((id) => id !== file.id));
      client.setQueriesData<string[]>({ queryKey: ['file-selection', session.user.id] }, (list) =>
        list?.filter((id) => id !== file.id),
      );
      void client.invalidateQueries({ queryKey: ['files'] });
      void client.invalidateQueries({ queryKey: ['quota'] });
      void client.invalidateQueries({ queryKey: ['archives'] });
      void client.invalidateQueries({ queryKey: ['task'] });
      void client.invalidateQueries({ queryKey: ['tasks'] });
    } catch (problem) {
      setError(problem);
    } finally {
      setBusy(false);
      setRemoving(undefined);
    }
  }
  const files = useQuery({
    queryKey: ['files', taskID, activeArchive?.id],
    queryFn: ({ signal }) => loadLibrary(taskID, signal),
    placeholderData: (previous) => previous,
  });
  async function archive() {
    const available = new Set(files.data?.filter((f) => !f.is_archive).map((f) => f.id));
    const ids = selected.filter((id) => available.has(id));
    if (activeArchive || submission.current.inFlight || ids.length === 0 || ids.length > 200) return;
    const body = JSON.stringify({ file_ids: ids });
    if (submission.current.body !== body)
      submission.current = { body, key: crypto.randomUUID(), inFlight: false };
    submission.current.inFlight = true;
    setBusy(true);
    setError(undefined);
    try {
      const a = await api<{ id: string }>('/api/v1/archives', {
        method: 'POST',
        headers: { 'X-CSRF-Token': session.csrf, 'Idempotency-Key': submission.current.key },
        body,
      });
      setIDs([]);
      void client.invalidateQueries({ queryKey: ['archives'] });
      navigate(`/archives/${a.id}`, { state: { download: a.id } });
    } catch (problem) {
      setError(problem);
      if (problem instanceof ApiError && problem.status === 404) {
        setIDs([]);
        void client.invalidateQueries({ queryKey: ['files'] });
      }
    } finally {
      submission.current.inFlight = false;
      setBusy(false);
    }
  }
  return (
    <section className="panel wide">
      <div className="list-heading">
        <h1>
          <Icon name="folder" />
          我的文件
        </h1>
        <Storage />
      </div>
      <p>空间紧张时，可重新打包的 ZIP 闲置 1 小时后、已完整取回的原文件闲置 24 小时后可能提前清理。请及时保存到本机。</p>
      {taskID && (
        <div className="actions">
          <Link to="/files">查看全部文件</Link>
          <Link to={`/tasks/${encodeURIComponent(taskID)}`}>返回任务</Link>
        </div>
      )}
      {files.isError && <ErrorMessage error={files.error} />}
      {files.isPending && <p role="status">正在读取文件…</p>}
      {files.data?.length === 0 && (
        <Empty icon="folder" title={taskID ? '这项任务没有可下载的文件' : '还没有可下载的文件'}>
          <p>{taskID ? '文件可能已过期或被删除。' : '先添加下载链接，任务完成后，文件就会出现在这里。'}</p>
          <Link className="button" to="/tasks">前往下载任务</Link>
        </Empty>
      )}
      {error != null && <ErrorMessage error={error} />}
      {activeArchive && (
        <p role="status">
          正在打包文件。<Link to={`/archives/${activeArchive.id}`}>查看打包进度</Link>
        </p>
      )}
      {files.data && <FileLibrary files={files.data} ids={selected} select={setIDs} remove={setRemoving}
        archive={() => void archive()} active={!!activeArchive} busy={busy} />}
      {removing && (
        <dialog
          ref={(el) => {
            if (el && !el.open) el.showModal();
          }}
          aria-labelledby="confirm-title"
          onCancel={(event) => {
            if (busy) event.preventDefault();
            else setRemoving(undefined);
          }}
        >
          <h2 id="confirm-title">确认删除文件？</h2>
          <p>
            删除后无法取回「{removing.name}」。
            {removing.task_title &&
              removing.task_title !== removing.name &&
              `来自任务「${removing.task_title}」。`}
          </p>
          <div className="actions">
            <button className="secondary" disabled={busy} onClick={() => setRemoving(undefined)}>
              取消
            </button>
            <button className="destructive" disabled={busy} onClick={() => void remove(removing)}>
              确认删除
            </button>
          </div>
        </dialog>
      )}
    </section>
  );
}

type Archive = Omit<components['schemas']['Archive'], 'error'> & { error?: Issue };
function ArchiveProgress({ archive }: { archive: Archive }) {
  if (!['queued', 'running'].includes(archive.status)) return null;
  const progress = archive.progress;
  const total = Number(progress?.total_bytes);
  const percent = total > 0 && progress && !progress.saving
    ? Math.min(99, Math.floor(Number(progress.processed_bytes) * 100 / total)) : undefined;
  return <div className="archive-progress">
    <div><strong>{archive.status === 'queued' ? '等待打包' : !progress ? '正在准备文件' :
      progress.saving ? '正在保存 ZIP' : `正在压缩${percent == null ? '' : ` · ${percent}%`}`}</strong>
      {progress && <span>{progress.completed_files} / {archive.file_count} 个文件 · {formatBytes(progress.processed_bytes)} / {formatBytes(progress.total_bytes)}</span>}
    </div>
    <progress aria-label="打包进度" max={100} value={percent} />
  </div>;
}

function Archives({ session }: { session: Session }) {
  const location = useLocation();
  const id = location.pathname.split('/')[2];
  const navigate = useNavigate();
  const requested = useRef('');
  const client = useQueryClient();
  const query = useQuery({
    queryKey: ['archives', id],
    queryFn: async ({ signal }) =>
      id
        ? { items: [await api<Archive>(`/api/v1/archives/${id}`, { signal })] }
        : api<{ items: Archive[] }>('/api/v1/archives', { signal }),
    refetchInterval: (state) =>
      state.state.data?.items.some((item) => ['queued', 'running'].includes(item.status))
        ? 1200 : id && state.state.data ? false : 5000,
  });
  const detail = id ? query.data?.items[0] : undefined;
  useEffect(() => {
    if (!detail || detail.id !== location.state?.download || requested.current === detail.id ||
        detail.status !== 'ready' || !detail.file_id) return;
    requested.current = detail.id;
    requestDownload(detail.file_id);
    navigate(location.pathname, { replace: true, state: { requested: detail.id } });
  }, [detail, location, navigate]);
  const [error, setError] = useState<unknown>();
  const [cancelling, setCancelling] = useState(false);
  async function cancel(id: string) {
    if (cancelling) return;
    setCancelling(true);
    setError(undefined);
    try {
      await api(`/api/v1/archives/${id}/cancel`, {
        method: 'POST',
        headers: { 'X-CSRF-Token': session.csrf },
      });
      await client.invalidateQueries({ queryKey: ['archives'] });
      void client.invalidateQueries({ queryKey: ['files'] });
    } catch (problem) {
      setError(problem);
    } finally {
      setCancelling(false);
    }
  }
  return (
    <section className="panel wide">
      {id && (
        <Link className="back" to="/archives">
          返回打包记录
        </Link>
      )}
      <div className="list-heading">
        <h1>
          <Icon name="box" />
          {id ? '打包详情' : '打包记录'}
        </h1>
        {!id && !query.data?.items.some((item) => ['queued', 'running'].includes(item.status)) && (
          <Link className="button secondary" to="/files">
            选择文件打包
          </Link>
        )}
      </div>
      {query.isPending && <p role="status">正在读取压缩包…</p>}
      {query.isError && <ErrorMessage error={query.error} />}
      {error != null && <ErrorMessage error={error} />}
      <ul className="rows">
        {query.data?.items.map((a) => (
          <li key={a.id}>
            <div className="archive-row">
              <Icon name="zip" />
              <div>
                {id ? (
                  <strong>archive-{a.id.slice(0, 8)}.zip</strong>
                ) : (
                  <Link className="filename" to={`/archives/${a.id}`}>
                    archive-{a.id.slice(0, 8)}.zip
                  </Link>
                )}
                {a.created_at && (
                  <p className="task-meta">
                    {a.file_count} 个文件 · {fileTime(a.created_at)} 创建
                  </p>
                )}
                {a.expires_at && <p className="task-meta">{fileTime(a.expires_at)} 到期</p>}
              </div>
              <span className={`task-state state-${a.status}`}>
                {a.status === 'ready' && !a.file_id
                  ? 'ZIP 已过期或已删除'
                  : a.status === 'running'
                    ? '打包中'
                    : (stateNames[a.status] ?? a.status)}
              </span>
              {a.status === 'ready' && a.file_id && <Retrieve id={a.file_id} zip />}
              {['queued', 'running'].includes(a.status) && (
                <button className="plain danger" disabled={cancelling} onClick={() => void cancel(a.id)}>
                  {cancelling ? '正在取消…' : '取消打包'}
                </button>
              )}
            </div>
            <ArchiveProgress archive={a} />
            {id && location.state?.download === a.id && ['queued', 'running'].includes(a.status) && (
              <p className="task-meta">留在此页，打包完成后将自动下载。也可以稍后到「打包记录」下载。</p>
            )}
            {id && location.state?.requested === a.id && a.file_id && (
              <p role="status" className="task-meta">已请求下载。如未开始，请点击「下载 ZIP」。</p>
            )}
            {id && a.status === 'ready' && a.file_id && <p className="task-meta">下载后，打开 ZIP 并选择「解压」即可查看文件。</p>}
            {a.error && <IssueMessage issue={a.error} />}
            {id && ['failed', 'cancelled'].includes(a.status) && <Link to="/files">重新选择文件打包</Link>}
            {a.inputs && (
              <section className="archive-inputs">
                <h2>{a.status === 'ready' ? '包内文件' : '打包来源'}</h2>
                <ol>
                  {a.inputs.map((item, index) => (
                    <li key={index}>
                      {item.stored_name ||
                        (a.status === 'ready' && item.name
                          ? '原名 ' + item.name + ' · 包内名称未知'
                          : item.name) ||
                        '原文件已清理'}
                      {item.stored_name && item.name !== item.stored_name && ` · 原名 ${item.name}`}
                      {item.task_title && item.task_title !== item.name && ` · 来自任务 ${item.task_title}`}
                    </li>
                  ))}
                </ol>
              </section>
            )}
          </li>
        ))}
      </ul>
      {query.data?.items.length === 0 && (
        <Empty icon="zip" title="还没有打包记录">
          在“我的文件”中勾选任务或文件，再点“打包下载”。
        </Empty>
      )}
    </section>
  );
}

type Policy = {
  quota_bytes: string;
  max_running: number;
  priority: number;
  downloaders: string[] | null;
  version: number;
};
type Profile = {
  running_limit?: number;
  id: string;
  display_name: string;
  role: string;
  disabled: boolean;
  bytes: string;
  running: number;
  reserved_bytes: string;
  download_speed_bps?: number;
  policy: Policy;
};
type Token = { id: string; label: string; created_at: number; expires_at: number; revoked_at: number | null };
type Overview = Pick<
  NonNullable<operations['adminOverview']['responses'][200]['content']['application/json']>,
  'activity' | 'downloader_activity' | 'top_users'
> & {
  sampled_at: string;
  alerts?: HostAlert[];
  traffic?: Fields;
  queue: Record<string, number>;
  storage: Record<string, string>;
  host: Record<string, unknown>;
  process: Record<string, unknown>;
  downloaders: components['schemas']['AdminDownloader'][];
};

const slotStates: Record<string, string> = {
  ...stateNames,
  complete: '等待交付',
  standby: '等待主路交付',
  stopping: '取消中',
  stopped: '停止后清理中',
  failed: '失败后清理中',
};

function DownloaderSlots({ item }: { item: components['schemas']['AdminDownloader'] }) {
  return (
    <>
      <Gauge label="已占槽位 / 上限" value={item.running} max={item.slots} />
      {item.running > 0 && (
        <table className="slot-occupants" aria-label={`${engineNames[item.id] ?? item.id} 槽位明细`}>
          <thead>
            <tr><th>提交人</th><th>路线</th><th>状态</th><th>任务编号</th></tr>
          </thead>
          <tbody>
            {item.slot_occupants.map((slot) => (
              <tr key={`${slot.task_id}-${slot.race}`}>
                <td><Link to={`/admin/users/${slot.owner_id}`}>{slot.owner_name || slot.owner_id}</Link></td>
                <td>{slot.race ? '竞速' : '主路'}</td>
                <td>{slotStates[slot.state] ?? slot.state}</td>
                <td><Link to={`/admin/tasks/${slot.task_id}`}>{slot.task_id}</Link></td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </>
  );
}

function DashboardFields({ fields }: { fields: Record<string, unknown> }) {
  const status = fields.field_status as Record<string, string> | undefined;
  return (
    <dl>
      {Object.entries(fields)
        .filter(([key]) => Object.hasOwn(metricLabels, key))
        .map(([key, value]) => (
          <div key={key}>
            <dt>{metricLabels[key]}</dt>
            <dd>
              {metricValue(key, value)}
              {key !== 'status' && status?.[key] === 'stale' ? '（已过期）' : ''}
            </dd>
          </div>
        ))}
    </dl>
  );
}

function Admin({ session }: { session: Session }) {
  const location = useLocation();
  const client = useQueryClient();
  const [status, setStatus] = useState(new URLSearchParams(location.search).get('status') ?? '');
  const [backend, setBackend] = useState(new URLSearchParams(location.search).get('backend') ?? '');
  const [owner, setOwner] = useState(new URLSearchParams(location.search).get('user') ?? '');
  const [cursor, setCursor] = useState('');
  const admin = session.user.role === 'admin';
  const tab = location.pathname.split('/')[2] ?? '';
  const userId = location.pathname.split('/')[3];
  const query = useQuery({
    queryKey: ['overview'],
    queryFn: ({ signal }) => api<Overview>('/api/v1/admin/overview', { signal }),
    enabled: admin && (!tab || tab === 'downloaders'),
    refetchInterval: 5000,
  });
  const [userSearch, setUserSearch] = useState('');
  const userFilter = (
    <form
      className="actions"
      onSubmit={(event) => {
        event.preventDefault();
        setUserSearch(String(new FormData(event.currentTarget).get('q') ?? '').trim());
        setOwner('');
        setCursor('');
      }}
    >
      <label>
        查找用户
        <input type="search" name="q" placeholder="姓名或用户 ID" />
      </label>
      <button className="secondary">查找</button>
    </form>
  );
  const users = useQuery({
    queryKey: ['admin-users', userSearch],
    queryFn: ({ signal }) =>
      api<{ items: Profile[] }>(
        '/api/v1/admin/users' + (userSearch ? '?q=' + encodeURIComponent(userSearch) : ''),
        { signal },
      ),
    enabled: admin && ((tab === 'users' && !userId) || tab === 'queue'),
  });
  const adminEngines = useQuery({
    queryKey: ['admin-engines'],
    queryFn: ({ signal }) => api<{ items: Overview['downloaders'] }>('/api/v1/admin/downloaders', { signal }),
    enabled: admin && (tab === 'queue' || (!!userId && tab === 'users')),
  });
  const queue = useQuery({
    queryKey: ['admin-queue', status, backend, owner, cursor],
    queryFn: ({ signal }) =>
      api<{ items: (Task & { owner_id: string; owner_name: string })[]; next_cursor: string }>(
        `/api/v1/admin/queue?${new URLSearchParams({ status, backend, user: owner, cursor })}`,
        { signal },
      ),
    enabled: admin && tab === 'queue',
    refetchInterval: 5000,
  });
  const activeQueue = useQuery({
    queryKey: ['admin-queue', 'active'],
    queryFn: ({ signal }) =>
      api<{ items: (Task & { owner_id: string; owner_name: string })[] }>(
        '/api/v1/admin/queue?status=active',
        { signal },
      ),
    enabled: admin && !tab,
    refetchInterval: 3000,
  });
  const policy = useQuery({
    queryKey: ['admin-selection'],
    queryFn: ({ signal }) =>
      api<{ source_policy: string; strategies: string[] }>('/api/v1/admin/selection', { signal }),
    enabled: admin && tab === 'downloaders',
  });
  if (!admin)
    return (
      <section className="panel">
        <h1>无法访问此页面</h1>
        <p role="alert">需要管理员权限。</p>
        <Link to="/tasks">返回下载任务</Link>
      </section>
    );
  return (
    <section className="panel wide">
      <h1>
        <Icon name="gear" />
        管理中心
      </h1>
      <nav aria-label="管理区">
        <NavLink to="/admin" end>
          总览
        </NavLink>
        <NavLink to="/admin/downloaders">下载器</NavLink>
        <NavLink to="/admin/queue">任务</NavLink>
        <NavLink to="/admin/users">用户</NavLink>
        <NavLink to="/admin/storage">存储</NavLink>
        <NavLink to="/admin/audit">审计</NavLink>
      </nav>
      {(!tab || tab === 'downloaders') && query.isError && <ErrorMessage error={query.error} />}
      {(!tab || tab === 'downloaders') && query.isPending && <p role="status">正在读取管理数据…</p>}
      {((tab === 'users' && !userId) || tab === 'queue') &&
        (userSearch || users.data?.items.length === 100) &&
        userFilter}
      {tab === 'queue' && userSearch && !users.isPending && (
        <p role="status">找到 {users.data?.items.length ?? 0} 位用户，请在提交人中选择。</p>
      )}
      {tab === 'queue' && users.isError && <ErrorMessage error={users.error} />}
      {tab === 'queue' &&
        (queue.isPending ? (
          <p role="status">正在读取队列…</p>
        ) : (
          queue.data?.items.length === 0 && <p>暂无任务。</p>
        ))}
      {tab === 'users' &&
        !userId &&
        (users.isPending ? (
          <p role="status">正在读取用户…</p>
        ) : (
          users.data?.items.length === 0 && <p>暂无用户。</p>
        ))}
      {!tab && query.data && (
        <AdminOverview
          {...query.data}
          byDownloader={query.data.downloader_activity}
          users={query.data.top_users}
          tasks={activeQueue.data?.items}
          loading={
            activeQueue.isError ? (
              <ErrorMessage error={activeQueue.error} />
            ) : activeQueue.isPending ? (
              <p role="status">正在读取活动任务…</p>
            ) : null
          }
          diagnostics={
            <>
              {typeof query.data.host.reason === 'string' && (
                <p>{metricValue('reason', query.data.host.reason)}</p>
              )}
              <OverviewCharts queue={query.data.queue} host={query.data.host} storage={query.data.storage} />
              <ResourceHistory downloaders={query.data.downloaders.map((item) => item.id)} />
              <div className="metrics">
                <section>
                  <h3>主机</h3>
                  <DashboardFields fields={query.data.host} />
                </section>
                <section>
                  <h3>应用进程</h3>
                  <DashboardFields fields={query.data.process} />
                </section>
                {query.data.traffic && (
                  <section>
                    <h3>业务流量</h3>
                    <DashboardFields fields={query.data.traffic} />
                  </section>
                )}
              </div>
            </>
          }
        />
      )}
      {tab === 'downloaders' && (
        <>
          {policy.data && (
            <p className="task-meta">
              来源策略{' '}
              {policy.data.source_policy === 'protocol_only'
                ? '按下载器支持的协议识别'
                : policy.data.source_policy}
            </p>
          )}
          <ul className="record-list">
            {query.data?.downloaders.map((item) => (
              <li key={item.id}>
                <h2>{engineNames[item.id] ?? item.id}</h2>
                <p>
                  {item.available ? '已启用' : '暂不可用'} · 排队 {item.queued} · 已完成 {item.ready} · 失败{' '}
                  {item.failed}
                </p>
                <DownloaderSlots item={item} />
                {item.id === 'surge' ? <SurgeDownloaderHealth session={session} /> : <DownloaderAccount id={item.id} session={session} />}
                {(item.id === 'baidu' || item.id === 'xunlei') && <DownloaderSessionHealth id={item.id} />}
                {item.telemetry && <DashboardFields fields={item.telemetry} />}
                {item.available && item.configured_slots > 0 && (
                  <SlotForm
                    key={`${item.id}-${item.slots}`}
                    id={item.id}
                    slots={item.slots}
                    capacity={Math.min(1024, item.configured_slots)}
                    session={session}
                    onSaved={() => void client.invalidateQueries({ queryKey: ['overview'] })}
                  />
                )}
              </li>
            ))}
          </ul>
        </>
      )}
      {tab === 'queue' && (
        <>
          <div className="filter-bar">
            <label>
              任务状态
              <select
                value={status}
                onChange={(e) => {
                  setStatus(e.target.value);
                  setCursor('');
                }}
              >
                <option value="">全部</option>
                <option value="active">运行中（含派发与保存）</option>
                {Object.entries(stateNames).map(([id, text]) => (
                  <option value={id} key={id}>
                    {text}
                  </option>
                ))}
              </select>
            </label>
            <label>
              下载器
              <select
                value={backend}
                onChange={(e) => {
                  setBackend(e.target.value);
                  setCursor('');
                }}
              >
                <option value="">全部</option>
                {adminEngines.data?.items.map(({ id }) => (
                  <option value={id} key={id}>
                    {engineNames[id] ?? id}
                  </option>
                ))}
              </select>
            </label>
            <label>
              提交人
              <select
                value={owner}
                onChange={(e) => {
                  setOwner(e.target.value);
                  setCursor('');
                }}
              >
                <option value="">全部用户</option>
                {owner && !users.data?.items.some((u) => u.id === owner) && (
                  <option value={owner}>{owner}</option>
                )}
                {users.data?.items.map((u) => (
                  <option key={u.id} value={u.id}>
                    {u.display_name}
                  </option>
                ))}
              </select>
            </label>
          </div>
          {queue.isError ? (
            <ErrorMessage error={queue.error} />
          ) : (
            <TaskLog items={queue.data?.items ?? []} admin />
          )}
          {cursor && (
            <button className="secondary" onClick={() => setCursor('')}>
              返回第一页
            </button>
          )}
          {queue.data?.next_cursor && (
            <button className="secondary" onClick={() => setCursor(queue.data?.next_cursor ?? '')}>
              下一页
            </button>
          )}
        </>
      )}
      {tab === 'tasks' && userId && <AdminTaskDetail id={userId} />}
      {tab === 'storage' && <AdminStorage showFields={(fields) => <DashboardFields fields={fields} />} />}
      {tab === 'audit' && <AdminAudit />}
      {tab === 'users' &&
        (userId ? (
          adminEngines.isError ? (
            <ErrorMessage error={adminEngines.error} />
          ) : adminEngines.data ? (
            <UserSettings key={userId} session={session} id={userId} engines={adminEngines.data.items} />
          ) : (
            <p>正在读取下载器…</p>
          )
        ) : users.isError ? (
          <ErrorMessage error={users.error} />
        ) : (
          <ul className="rows">
            {users.data?.items.map((u) => (
              <li key={u.id} className="user-row">
                <div>
                  <Link className="filename" to={`/admin/users/${u.id}`}>
                    {u.display_name}
                  </Link>
                  <p className="task-meta">
                    {u.role === 'admin' ? '管理员' : '用户'} · {u.disabled ? '已停用' : '正常'}
                  </p>
                </div>
                <Gauge label="已用空间" value={u.bytes} max={u.policy.quota_bytes} unit="bytes" />
                <Gauge label="运行任务" value={u.running} max={u.policy.max_running} />
                <Link to={`/admin/queue?user=${u.id}`}>查看任务</Link>
              </li>
            ))}
          </ul>
        ))}
    </section>
  );
}

function UserSettings({
  session,
  id,
  engines,
}: {
  session: Session;
  id: string;
  engines: Overview['downloaders'];
}) {
  const client = useQueryClient();
  const [error, setError] = useState<unknown>();
  const [token, setToken] = useState<{ id: string; token: string }>();
  const [busy, setBusy] = useState(false);
  const [feedback, setFeedback] = useState('');
  const user = useQuery({
    queryKey: ['admin-user', id],
    queryFn: ({ signal }) => api<Profile>(`/api/v1/admin/users/${id}`, { signal }),
  });
  const route = `/api/v1/admin/users/${id}/tokens`;
  const tokens = useQuery({
    queryKey: ['tokens', id],
    queryFn: ({ signal }) => api<{ items: Token[] }>(route, { signal }),
  });
  async function action(method: string, url: string, body?: unknown) {
    if (busy) return;
    setBusy(true);
    setError(undefined);
    setFeedback('');
    try {
      if (url === route && method === 'POST')
        setToken(
          await api<{ id: string; token: string }>(url, {
            method,
            headers: { 'X-CSRF-Token': session.csrf },
            body: JSON.stringify(body),
          }),
        );
      else
        await api(url, {
          method,
          headers: { 'X-CSRF-Token': session.csrf },
          body: body ? JSON.stringify(body) : undefined,
        });
      await Promise.all([
        client.invalidateQueries({ queryKey: ['admin-user', id] }),
        client.invalidateQueries({ queryKey: ['admin-users'] }),
        client.invalidateQueries({ queryKey: ['tokens', id] }),
      ]);
      if (method === 'PATCH') setFeedback(url.endsWith('/status') ? '账号状态已更新。' : '策略已保存。');
      if (url.endsWith('/status') || method === 'DELETE') setToken(undefined);
    } catch (problem) {
      setError(problem);
      if (method === 'PATCH' && problem instanceof ApiError && problem.status === 409) {
        await client.invalidateQueries({ queryKey: ['admin-user', id] });
        setFeedback('已重新读取策略，请核对后重试。');
      }
    } finally {
      setBusy(false);
    }
  }
  function exportToken() {
    if (!token) return;
    const url = URL.createObjectURL(new Blob([JSON.stringify(token, null, 2)], { type: 'application/json' }));
    const link = document.createElement('a');
    link.href = url;
    link.download = 'fetchlane-token.json';
    link.click();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  }
  if (user.isError) return <ErrorMessage error={user.error} />;
  if (!user.data) return <p>正在读取用户…</p>;
  const { policy } = user.data;
  return (
    <>
      <Link className="back" to="/admin/users">
        返回用户列表
      </Link>
      <h2>{user.data.display_name}</h2>
      <p>
        用量 {formatBytes(user.data.bytes)} · 预留 {formatBytes(user.data.reserved_bytes)} · 运行{' '}
        {user.data.running}/{policy.max_running} · 已采集下行{' '}
        {user.data.download_speed_bps == null ? '未提供' : `${formatBytes(user.data.download_speed_bps)}/s`}
      </p>
      {error != null && <ErrorMessage error={error} />} {feedback && <p role="status">{feedback}</p>}
      <form
        key={policy.version}
        onSubmit={(e) => {
          e.preventDefault();
          const f = new FormData(e.currentTarget);
          void action('PATCH', `/api/v1/admin/users/${id}/policy`, {
            quota_bytes: (BigInt(String(f.get('quota'))) * BigInt(String(f.get('unit')))).toString(),
            max_running: Number(f.get('concurrency')),
            priority: Number(f.get('priority')),
            downloaders: f.get('engine_policy') === 'all' ? null : f.getAll('engines'),
            version: policy.version,
          });
        }}
      >
        <QuotaInput bytes={policy.quota_bytes} />
        <label>
          运行任务上限
          <input
            name="concurrency"
            type="number"
            min="1"
            max={user.data.running_limit}
            defaultValue={policy.max_running}
            required
          />
        </label>
        <label>
          优先级
          <input name="priority" type="number" min="0" max="100" defaultValue={policy.priority} required />
        </label>
        <EnginePolicy current={policy.downloaders} engines={engines} />
        <button disabled={busy}>{busy ? '正在保存…' : '保存策略'}</button>
      </form>
      <div className="compose-tools">
        <Link to={`/admin/queue?user=${id}`}>查看用户任务</Link>
        {session.user.id !== id && (
          <button
            className="secondary"
            disabled={busy}
            onClick={() => {
              if (
                user.data.disabled ||
                window.confirm(
                  `停用「${user.data.display_name}」后，该用户将退出登录，所有 API Token 会被撤销。确认停用？`,
                )
              )
                void action('PATCH', `/api/v1/admin/users/${id}/status`, { disabled: !user.data.disabled });
            }}
          >
            {user.data.disabled ? '重新启用账号' : '停用账号'}
          </button>
        )}
      </div>
      <h2>API Token</h2>
      {!user.data.disabled && (
        <form
          onSubmit={(e) => {
            e.preventDefault();
            const f = new FormData(e.currentTarget);
            void action('POST', route, {
              label: f.get('label'),
              days: Number(f.get('days')),
              scopes: f.getAll('scope'),
            });
          }}
        >
          <label>
            用途
            <input name="label" required maxLength={100} />
          </label>
          <label>
            有效期（天）
            <input name="days" type="number" min="1" max="90" defaultValue="30" required />
          </label>
          <TokenScopes busy={busy} />
        </form>
      )}
      {token && (
        <div className="trend-panel" role="region" aria-label="一次性 Token">
          <p>请在关闭前保存 Token。</p>
          <input aria-label="Token 明文" readOnly value={token.token} />
          <button onClick={exportToken}>导出 JSON</button>{' '}
          <button onClick={() => setToken(undefined)}>关闭</button>
        </div>
      )}
      {tokens.isError && <ErrorMessage error={tokens.error} />}
      <ul>
        {tokens.data?.items.map((t) => (
          <li key={t.id}>
            {t.label} · {new Date(t.expires_at * 1000).toLocaleDateString()} ·{' '}
            {t.revoked_at ? (
              '已撤销'
            ) : (
              <button disabled={busy} onClick={() => void action('DELETE', `${route}/${t.id}`)}>
                撤销
              </button>
            )}
          </li>
        ))}
      </ul>
    </>
  );
}

function QuotaInput({ bytes }: { bytes: string }) {
  const units = [
    ['TiB', 1024n ** 4n],
    ['GiB', 1024n ** 3n],
    ['MiB', 1024n ** 2n],
    ['字节', 1n],
  ] as const;
  const initial = units.find(([, size]) => BigInt(bytes) % size === 0n)?.[1] ?? 1n;
  return (
    <div className="actions">
      <label>
        存储配额
        <input
          name="quota"
          pattern="[1-9][0-9]*"
          title="请输入正整数"
          inputMode="numeric"
          defaultValue={String(BigInt(bytes) / initial)}
          required
        />
      </label>
      <label>
        配额单位
        <select name="unit" defaultValue={String(initial)}>
          {units.map(([label, size]) => (
            <option value={String(size)} key={label}>
              {label}
            </option>
          ))}
        </select>
      </label>
    </div>
  );
}

function EnginePolicy({ current, engines }: { current: string[] | null; engines: Overview['downloaders'] }) {
  const [all, setAll] = useState(current === null);
  return (
    <>
      <label>
        下载器权限
        <select
          name="engine_policy"
          value={all ? 'all' : 'selected'}
          onChange={(e) => setAll(e.target.value === 'all')}
        >
          <option value="all">允许全部</option>
          <option value="selected">只允许勾选的下载器</option>
        </select>
      </label>
      {!all && (
        <fieldset className="token-scopes">
          <legend>可用下载器</legend>
          {engines.map(({ id, available }) => (
            <label key={id}>
              <input
                type="checkbox"
                name="engines"
                value={id}
                defaultChecked={current === null || current.includes(id)}
              />
              {engineNames[id] ?? id}
              {!available && '（暂不可用）'}
            </label>
          ))}
        </fieldset>
      )}
    </>
  );
}
