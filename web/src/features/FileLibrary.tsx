import { useEffect, useRef, useState } from 'react';
import { Link } from 'react-router';
import { api } from '../api/client';
import type { components } from '../api/generated';
import { FileIcon, Icon } from '../app/Artwork';
import { formatBytes } from './transfers';
import { Retrieve } from './Retrieve';

export type FileItem = components['schemas']['File'];

export async function loadLibrary(taskID: string, signal: AbortSignal) {
  // A task can span multiple API pages. Never offer a partial task as a whole selection.
  const files = new Map<string, FileItem>();
  let cursor = '';
  do {
    const params = new URLSearchParams({ cursor, task_id: taskID });
    const page = await api<{ items: FileItem[]; next_cursor?: string }>(`/api/v1/files?${params}`, {
      signal,
    });
    for (const file of page.items) files.set(file.id, file);
    cursor = page.next_cursor ?? '';
  } while (cursor);
  return [...files.values()];
}

export function requestDownload(id: string) {
  const link = document.createElement('a');
  link.href = `/api/v1/files/${encodeURIComponent(id)}/content`;
  link.download = '';
  document.body.append(link);
  link.click();
  link.remove();
}

export function fileTime(value: string) {
  return new Date(value).toLocaleString('zh-CN', { dateStyle: 'short', timeStyle: 'short', hour12: false });
}

function bytes(files: FileItem[]) {
  return formatBytes(files.reduce((sum, file) => sum + Number(file.bytes), 0));
}

function Check({
  label,
  count,
  total,
  disabled,
  toggle,
}: {
  label: string;
  count: number;
  total: number;
  disabled: boolean;
  toggle: () => void;
}) {
  return (
    <input
      type="checkbox"
      aria-label={label}
      disabled={disabled || !total}
      ref={(node) => {
        if (node) node.indeterminate = count > 0 && count < total;
      }}
      checked={total > 0 && count === total}
      onChange={toggle}
    />
  );
}

export function FileLibrary({
  files,
  ids,
  select,
  remove,
  archive,
  busy,
  active,
}: {
  files: FileItem[];
  ids: string[];
  select: (next: string[]) => void;
  remove: (file: FileItem) => void;
  archive: () => void;
  busy: boolean;
  active: boolean;
}) {
  const [search, setSearch] = useState('');
  const [open, setOpen] = useState<Record<string, boolean>>({});
  const [limit, setLimit] = useState(20);
  const [notice, setNotice] = useState('');
  const [sending, setSending] = useState(false);
  const timer = useRef<number | undefined>(undefined);
  useEffect(() => () => window.clearTimeout(timer.current), []);
  const groups = new Map<string, FileItem[]>();
  const zips: FileItem[] = [];
  const selected = new Set(ids);
  const chosen: FileItem[] = [];
  for (const file of files) {
    if (file.is_archive) {
      zips.push(file);
      continue;
    }
    if (selected.has(file.id)) chosen.push(file);
    const group = groups.get(file.task_id) ?? [];
    group.push(file);
    groups.set(file.task_id, group);
  }
  const keyword = search.trim().toLowerCase();
  const matches = [...groups].filter(
    ([, items]) =>
      !keyword ||
      items.some(
        (f) => f.name.toLowerCase().includes(keyword) || f.task_title?.toLowerCase().includes(keyword),
      ),
  );
  const preferZip = chosen.length > 1 && chosen.length <= 200 && !active;
  const visible = matches.flatMap(([, items]) => items);
  function count(items: FileItem[]) {
    return items.filter((f) => selected.has(f.id)).length;
  }
  function toggle(items: FileItem[]) {
    const next = new Set(chosen.map((f) => f.id));
    const all = count(items) === items.length;
    for (const f of items) {
      if (all) next.delete(f.id);
      else next.add(f.id);
    }
    select([...next]);
    setNotice('');
  }
  function download() {
    let sent = 0;
    function next() {
      requestDownload(chosen[sent++].id);
      setNotice(
        `已请求下载 ${sent} / ${chosen.length} 个文件。` +
          (chosen.length > 1 ? '如有提示，请允许浏览器下载多个文件。' : '请在浏览器下载列表查看。'),
      );
      if (sent < chosen.length) timer.current = window.setTimeout(next, 350);
      else setSending(false);
    }
    setSending(true);
    next();
  }
  function row(f: FileItem) {
    return (
      <li key={f.id} className="file-row">
        {f.is_archive ? (
          <span />
        ) : (
          <Check
            label={`选择 ${f.name}`}
            count={Number(selected.has(f.id))}
            total={1}
            disabled={busy || sending}
            toggle={() => toggle([f])}
          />
        )}
        <FileIcon name={f.name} />
        <div>
          <strong>{f.name}</strong>
          <p className="task-meta">
            {formatBytes(f.bytes)} · {fileTime(f.expires_at)} 到期
          </p>
          <details>
            <summary>文件信息</summary>
            <p>{f.bytes} B</p>
            {f.sha256 && <p>SHA-256 · {f.sha256}</p>}
          </details>
        </div>
        <div className="actions">
          <Retrieve id={f.id} zip={f.is_archive} />
          {f.in_active_archive ? (
            <span className="task-meta">正在打包，暂时无法删除</span>
          ) : (
            <button
              type="button"
              className="plain danger"
              disabled={busy || sending}
              onClick={() => remove(f)}
            >
              删除
            </button>
          )}
        </div>
      </li>
    );
  }
  return (
    <div className="library">
      {groups.size > 0 && (
        <>
          <p className="library-hint">勾选任务可选中整组，点任务名展开可逐个勾选。</p>
          <div className="library-tools">
            <strong>
              {matches.length} 个任务 · {visible.length} 个文件
            </strong>
            <input
              type="search"
              aria-label="搜索任务或文件"
              placeholder="搜索任务或文件"
              value={search}
              onChange={(e) => {
                setSearch(e.target.value);
                setLimit(20);
              }}
            />
          </div>
          <div className="library-bar">
            <div className="actions">
              <label>
                <Check
                  label="全选任务"
                  count={count(visible)}
                  total={visible.length}
                  disabled={busy || sending}
                  toggle={() => toggle(visible)}
                />
                {keyword ? '全选匹配任务' : '全选'}
              </label>
              <span role="status">
                已选 {chosen.length} 个文件{chosen.length > 0 && ` · ${bytes(chosen)}`}
                {keyword &&
                  chosen.length > count(visible) &&
                  `（含其他任务的 ${chosen.length - count(visible)} 个）`}
              </span>
              {!!chosen.length && (
                <button
                  className="plain"
                  disabled={busy || sending}
                  onClick={() => {
                    select([]);
                    setNotice('');
                  }}
                >
                  清空
                </button>
              )}
            </div>
            <div className="actions">
              {sending ? (
                <button
                  className="secondary"
                  onClick={() => {
                    window.clearTimeout(timer.current);
                    setSending(false);
                    setNotice('已停止发送后续下载请求。');
                  }}
                >
                  停止发送
                </button>
              ) : (
                <button
                  className={preferZip ? 'secondary' : ''}
                  disabled={busy || !chosen.length}
                  onClick={download}
                >
                  直接下载
                </button>
              )}
              <button
                className={preferZip ? '' : 'secondary'}
                disabled={busy || active || !chosen.length || chosen.length > 200 || sending}
                onClick={archive}
              >
                {busy ? '处理中…' : '打包下载'}
              </button>
            </div>
            {!notice && chosen.length <= 200 && <p>直接下载会逐个保存，打包下载会合成一个 ZIP 压缩包。</p>}
            {chosen.length > 200 && <p>每个 ZIP 最多包含 200 个文件，请分批打包。</p>}
            {notice && <p role="status">{notice}</p>}
          </div>
          {!matches.length && (
            <p>
              没有匹配的任务或文件。
              <button className="plain" onClick={() => setSearch('')}>
                清除搜索
              </button>
            </p>
          )}
          {matches.slice(0, limit).map(([task, items]) => {
            const title =
              items.find((f) => f.task_title)?.task_title ||
              (items.length === 1 ? items[0].name : '下载任务');
            const expanded = open[task] ?? (groups.size === 1 || !!keyword);
            const checked = count(items);
            return (
              <section key={task} className={`file-group${checked ? ' selected' : ''}`}>
                <div className="group-head">
                  <Check
                    label={`选择任务 ${title}`}
                    count={checked}
                    total={items.length}
                    disabled={busy || sending}
                    toggle={() => toggle(items)}
                  />
                  <button
                    className="plain group-toggle"
                    aria-expanded={expanded}
                    onClick={() => setOpen({ ...open, [task]: !expanded })}
                  >
                    <Icon name="folder" />
                    <span>
                      <strong>{title}</strong>
                      <small>
                        {checked ? `已选 ${checked} / ${items.length} 个文件` : `${items.length} 个文件`} ·{' '}
                        {bytes(items)}
                        {items[0].created_at && ` · ${fileTime(items[0].created_at)} 完成`}
                      </small>
                    </span>
                  </button>
                  <Link to={`/tasks/${task}`}>查看任务</Link>
                </div>
                {expanded && <ul className="rows">{items.map(row)}</ul>}
              </section>
            );
          })}
          {matches.length > limit && (
            <button className="secondary" onClick={() => setLimit(limit + 20)}>
              加载更多任务
            </button>
          )}
        </>
      )}
      {!!zips.length && (
        <details className="library-zips" open={!groups.size}>
          <summary>已打包的 ZIP（{zips.length}）</summary>
          <ul className="rows">{zips.map(row)}</ul>
        </details>
      )}
    </div>
  );
}
