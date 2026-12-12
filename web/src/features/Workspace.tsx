import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useRef, useState, type FormEvent } from 'react';
import { Link, NavLink, useLocation, useNavigate, useSearchParams } from 'react-router';
import type { components } from '../api/generated';
import { ApiError, api, type Issue, type Session } from '../api/client';
import { AdminAudit, AdminStorage, AdminTaskDetail, OwnTokens, ResourceHistory, SlotForm, TokenScopes, type HostAlert, type Fields } from './Management';
import { identifyLink, encodeTorrent, formatBytes } from './transfers';
import { ErrorMessage, IssueMessage } from '../app/App';

type Engine = components['schemas']['Downloader'];
type Parameter = components['schemas']['DownloaderParameter'];
const parameterNames: Record<string,string> = {split:'分片并发数',connections_per_server:'单服务器连接数',min_split_bytes:'最小分片字节数',max_download_bytes_per_second:'下载限速（0 为不限速）',connect_timeout_seconds:'连接超时（秒）',transfer_timeout_seconds:'传输超时（秒）',max_tries:'最大尝试次数',resume:'断点续传'};
type Task = Omit<components['schemas']['Task'], 'error'> & { error?: Issue };
type FileItem = components['schemas']['File'];
const stateNames: Record<string,string> = { queued:'排队',dispatching:'派发中',running:'下载中',reconciling:'待对账',finalizing:'移交中',ready:'已完成',failed:'失败',cancel_requested:'取消中',cancelled:'已取消' };
const waitingNames: Record<string,string> = {user_quota:'用户配额不足',platform_concurrency:'平台并发已满',user_concurrency:'用户并发已满',ssd_watermark:'SSD 到达水位',ssd_budget:'SSD 暂存预算不足',raid_budget:'RAID 暂存预算不足',raid_unavailable:'下载器未接入 RAID 暂存',persistent_budget:'持久卷预算不足',downloader_capacity:'下载器槽位已满',no_eligible_downloader:'没有可用后端',storage_unavailable:'存储卷不可用',user_disabled:'账号已停用'};
const sourceNames: Record<string,string> = { url:'URL',baidu_path:'百度网盘路径',baidu_file_id:'百度网盘文件 ID',baidu_share:'百度分享链接' };
const engineNames: Record<string,string> = { xunlei:'迅雷',baidu:'百度网盘',aria2:'aria2',fixture:'测试下载器' };

export function Workspace({session}: {session:Session}) {
 const {pathname}=useLocation();
 return <div className="workspace"><nav aria-label="工作区">
   <NavLink to="/tasks">任务</NavLink><NavLink to="/files">成品</NavLink><NavLink to="/archives">归档</NavLink>
   {session.user.role==='admin' && <NavLink to="/admin">管理</NavLink>}
 </nav>
 {pathname==='/tasks/new' ? <NewTask session={session}/> : pathname.startsWith('/tasks/') ? <TaskDetail key={pathname} session={session} id={pathname.slice(7)}/> : pathname==='/files' ? <Files session={session}/> : pathname.startsWith('/archives') ? <Archives session={session}/> : pathname==='/account/tokens' ? <OwnTokens session={session}/> : pathname.startsWith('/admin') ? <Admin session={session}/> : <TaskList session={session}/>}
 </div>;
}

function NewTask({session,quick=false}: {session:Session;quick?:boolean}) {
 const navigate=useNavigate();
 const capabilities=useQuery({queryKey:['downloaders'],queryFn:({signal})=>api<{items:Engine[]}>('/api/v1/downloaders',{signal})});
 const [kind,setKind]=useState('url');
 const [engine,setEngine]=useState('');
 const [source,setSource]=useState('');
 const [torrent,setTorrent]=useState<File>();
 const [extraction,setExtraction]=useState('');
 const [created,setCreated]=useState<Task>();
 const busy=useRef(false);
 const client=useQueryClient();
 const fileInput=useRef<HTMLInputElement>(null);
 const [settings,setSettings]=useState<Record<string,string>>({});
 const [pending,setPending]=useState(false);
 const [error,setError]=useState<unknown>();
 const previous=useRef({encoded:'',key:''});
 const engines=capabilities.data?.items??[];
 function sourceType(value: string, file?:File) {
   if (file) return {kind:'torrent_file',scheme:'torrent_file'};
   return kind === 'url' ? identifyLink(value) : {kind,scheme:kind};
 }
 function available(type: {kind:string;scheme:string}) {
   return engines.filter(item => item.available && item.source_kinds.includes(type.kind) && (!type.scheme || item.protocols.includes(type.scheme)));
 }
 const type=sourceType(source.trim(),torrent);
 const validFile = !torrent || (torrent.name.toLowerCase().endsWith('.torrent') && torrent.size>0 && torrent.size<=2*1024*1024);
 const active = available(type);
 const selected = engine ? active.filter(item=>item.id===engine) : active;
 const parameters = Array.from(new Map(selected.flatMap(item => item.parameters.map(p => [p.name, p] as const))).values());
 const explicit=Object.entries(settings).filter(([,value])=>value!=='');
 function fits(parameter: Parameter, value: string) {
  if (parameter.type === 'boolean') return value === 'true' || value === 'false';
  const number = Number(value);
  return /^-?\d+$/.test(value) && Number.isSafeInteger(number) && number >= (parameter.minimum ?? -Infinity) && number <= (parameter.maximum ?? Infinity);
 }
 const eligible=selected.filter(item=>explicit.every(([name,value])=>{
  const param=item.parameters.find(p=>p.name===name);
  return param!==undefined&&fits(param,value);
 }));
 async function submitValue(value:string, file?:File) {
  if (busy.current || !validFile || (!value && !file)) return;
  const link=sourceType(value,file);
  if(!link.scheme || (quick ? !available(link).length : !eligible.length)) return;
  const field=link.kind==='baidu_path'?'path':link.kind==='baidu_file_id'?'file_id':'url';
  const options=Object.fromEntries(explicit.map(([name,text])=>[name,parameters.find(p=>p.name===name)?.type==='boolean'?text==='true':Number(text)]));
  busy.current=true;setPending(true);setError(undefined);
  try {
    const taskSource=file?{kind:'torrent_file',name:file.name,torrent:await encodeTorrent(file)}:{kind:link.kind,[field]:value,...(link.kind==='baidu_share'&&extraction?{extraction_code:extraction}:{})};
    const encoded=JSON.stringify({...(explicit.length?{options}:{}),source:taskSource,selection:engine?{mode:'manual',downloader_id:engine}:{mode:'smart'}});
    if(previous.current.encoded!==encoded || created) previous.current={encoded,key:crypto.randomUUID()};
    const task=await api<Task>('/api/v1/tasks',{method:'POST',headers:{'X-CSRF-Token':session.csrf,'Idempotency-Key':previous.current.key},body:encoded});
    void client.invalidateQueries({queryKey:['tasks']});
    if (quick) { setCreated(task);setSource('');setTorrent(undefined); }
    else navigate(`/tasks/${task.id}`);
  } catch(problem){setError(problem);}
  finally{busy.current=false;setPending(false);}
 }
 function submit(event:FormEvent<HTMLFormElement>) { event.preventDefault();void submitValue(source.trim(),torrent); }
 return <section className={quick?'composer':'panel wide composer-full'} aria-label="提交下载">{!quick&&<h1>提交下载</h1>}
 <form onSubmit={submit}>
 {!quick&&<label>来源类型<select value={kind} onChange={e=>{setKind(e.target.value);setEngine('');setSource('');setTorrent(undefined);setSettings({})}}>{Object.entries(sourceNames).map(([id,label])=><option key={id} value={id}>{id==='url'?'自动识别链接':label}</option>)}</select></label>}
 <div className="compose-row"><label>{quick?'下载链接':sourceNames[kind]}<input name="source" autoComplete="off" placeholder="粘贴下载链接" value={source} disabled={!!torrent} onChange={e=>setSource(e.target.value)} onPaste={e=>{
  const value=e.clipboardData.getData('text').trim();
  if(!quick||!value||!sourceType(value).scheme||!available(sourceType(value)).length) return;
  e.preventDefault();setSource(value);void submitValue(value);
 }}/></label>
 <button disabled={pending||!validFile||(!source.trim()&&!torrent)||!type.scheme||eligible.length===0}>{pending?'正在提交…':quick?'开始下载':'提交'}</button></div>
 <div className="compose-tools"><input ref={fileInput} tabIndex={-1} hidden type="file" accept=".torrent,application/x-bittorrent" onChange={e=>{setTorrent(e.target.files?.[0]);e.target.value='';setSource('');setEngine('');setSettings({});}}/>
 <button type="button" className="secondary" onClick={()=>fileInput.current?.click()}>上传 BT 种子</button>
 {torrent&&<><span className="task-meta">{torrent.name}</span><button type="button" className="secondary" onClick={()=>setTorrent(undefined)}>移除种子</button></>}
 {quick&&<Link to="/tasks/new">手选与参数</Link>}</div>
 {!validFile&&<p role="alert">请选择不超过 2 MiB 的 .torrent 文件。</p>}
 {kind==='baidu_share'&&<label>提取码<input name="code" autoComplete="off" value={extraction} onChange={e=>setExtraction(e.target.value)}/></label>}
 {!quick&& <label>下载器<select value={engine} onChange={e=>{setEngine(e.target.value);setSettings({});}}><option value="">智能选择</option>{active.map(item=><option value={item.id} key={item.id}>{engineNames[item.id]??item.id}</option>)}</select></label>}
 {!capabilities.isPending && active.length===0 && (source || torrent || kind!=='url') && <p>此类来源暂无可用下载器。</p>}
 {!quick&&parameters.length>0&&<fieldset><legend>可选下载参数</legend>{parameters.map(p=><label key={p.name}>{parameterNames[p.name]??p.label}
   {p.type==='boolean'?<select value={settings[p.name]??''} onChange={e=>setSettings({...settings,[p.name]:e.target.value})}><option value="">使用引擎默认</option><option value="true">启用</option><option value="false">关闭</option></select>:<input type="number" step="1" min={p.minimum} max={p.maximum} value={settings[p.name]??''} placeholder="使用引擎默认" onChange={e=>setSettings({...settings,[p.name]:e.target.value})}/>}
 </label>)}</fieldset>}
 {explicit.length>0&&eligible.length===0&&<p role="alert">当前协议与参数组合没有可用下载器。</p>}
 {!engine&&explicit.length>0&&eligible.length>0&&<p>符合参数的下载器：{eligible.map(item=>engineNames[item.id]??item.id).join('、')}</p>}
 </form>
 {quick&&<ProtocolHints engines={engines}/>}
 <ul className="engine-strip" aria-label="下载器状态">{engines.map(item=><li key={item.id}>{engineNames[item.id]??item.id} · {item.available?'可用':'暂不可用'}</li>)}</ul>
 {capabilities.isError&&<ErrorMessage error={capabilities.error}/>} {error!=null&&<ErrorMessage error={error}/>}
 {created&&<p role="status">任务已建立 · <Link to={`/tasks/${created.id}`}>查看进度</Link></p>}</section>;
}

function ProtocolHints({engines}: {engines:Engine[]}) {
 const protocols=new Set(engines.filter(item=>item.available).flatMap(item=>item.protocols));
 const labels: [string[],string][] = [[['http','https'],'HTTP(S)'],[['ftp'],'FTP'],[['sftp'],'SFTP'],[['magnet'],'磁力'],[['torrent_url','torrent_file'],'BT 种子'],[['thunder'],'迅雷链接'],[['ed2k'],'电驴']];
 const supported=labels.filter(([names])=>names.some(name=>protocols.has(name))).map(([,label])=>label);
 return supported.length>0?<p className="protocol-line">当前支持 {supported.join(' · ')}</p>:null;
}

function TaskMeter({task}: {task:Task}) {
 return <div className="task-meter"><div className="meter-line"><progress aria-label="下载进度" value={task.progress} max="100"/><strong>{Number(task.progress.toFixed(1))}%</strong></div>
 <div className="task-facts"><span>{formatBytes(task.received_bytes)}{task.total_bytes&&` / ${formatBytes(task.total_bytes)}`}{task.downloader_id==='xunlei'&&task.status!=='ready'&&task.total_bytes&&task.received_bytes&&'（估算）'}</span>
 {task.status==='running'&&<span>实时速率 {task.speed_bps!=null?`${formatBytes(task.speed_bps)}/s`:'未提供'}</span>}
 {task.status==='ready'&&<span>平均速率 {task.average_bps!=null?`${formatBytes(task.average_bps)}/s`:'未提供'}</span>}</div></div>;
}

function taskState(t:Task) {
 return t.status==='running' && ['PHASE_TYPE_PAUSED','paused'].includes(t.native_state??'')?'已暂停':stateNames[t.status]??t.status;
}

function TaskList({session}: {session:Session}){
 const [cursor,setCursor]=useState('');
 const [status,setStatus]=useState('');
 const query=useQuery({queryKey:['tasks',cursor,status],queryFn:({signal})=>api<{items:Task[];next_cursor:string}>(`/api/v1/tasks?${new URLSearchParams({cursor,status})}`,{signal}),refetchInterval:2000});
 return <><section className="download-hero"><div className="list-heading"><h1>下载任务</h1></div><NewTask session={session} quick/></section>
 <section className="panel wide"><div className="list-heading"><h2>任务列表</h2>
 <label>状态<select value={status} onChange={e=>{setStatus(e.target.value);setCursor('')}}><option value="">全部</option>{Object.entries(stateNames).map(([id,label])=><option key={id} value={id}>{label}</option>)}</select></label></div>
 {query.isPending&&<p>正在读取任务…</p>}{query.isError&&<ErrorMessage error={query.error}/>}
 {query.data?.items.length===0&&<p>暂无任务。</p>}
 <ul className="task-cards">{query.data?.items.map(t=><li key={t.id}>
 <div className="task-top"><Link to={`/tasks/${t.id}`}>{t.title||t.id.slice(0,8)}</Link><span className={`task-state state-${t.status}`}>{taskState(t)}</span></div>
 <p className="task-meta">{t.downloader_id?(engineNames[t.downloader_id]??t.downloader_id):'待派发'} · {new Date(t.created_at).toLocaleString()}</p>
 <TaskMeter task={t}/>{t.status==='ready'&&<div className="task-actions">{t.primary_file_id?<a className="button secondary" href={`/api/v1/files/${t.primary_file_id}/content`}>取回文件</a>:<Link to={`/files?task_id=${t.id}`}>查看成品</Link>}</div>}{t.queue_reason&&<p className="task-meta">{waitingNames[t.queue_reason]??t.queue_reason}</p>}{t.error&&<IssueMessage issue={t.error}/>}
 </li>)}</ul>
 {cursor&&<button className="secondary" onClick={()=>setCursor('')}>返回第一页</button>}{query.data?.next_cursor&&<button className="secondary" onClick={()=>setCursor(query.data.next_cursor)}>下一页</button>}</section></>;
}

function TaskDetail({session,id}:{session:Session;id:string}){
 const client=useQueryClient();
 const [busy,setBusy]=useState(false);
 const [error,setError]=useState<unknown>();
 const retryKey=useRef('');
 const task=useQuery({queryKey:['task',id],queryFn:({signal})=>api<Task>(`/api/v1/tasks/${id}`,{signal}),refetchInterval:query=>['ready','failed','cancelled'].includes(query.state.data?.status??'')?false:2000});
 async function mutate(op:'cancel'|'retry'){
  if(busy)return;
  setBusy(true);setError(undefined);
  const headers:Record<string,string>={'X-CSRF-Token':session.csrf};
  if(op==='retry'){retryKey.current ||= crypto.randomUUID();headers['Idempotency-Key']=retryKey.current;}
  try{const result=await api<Task>(`/api/v1/tasks/${id}/${op}`,{method:'POST',headers});retryKey.current='';client.setQueryData(['task',id],result);void client.invalidateQueries({queryKey:['tasks']});}
  catch(problem){setError(problem);}finally{setBusy(false);}
 }
 const t=task.data;
 return <section className="panel"><h1>任务详情</h1>{task.isPending&&<p>正在读取任务…</p>}{task.isError&&<ErrorMessage error={task.error}/>}
 {t&&<><h2 className="file-title">{t.title||t.id}</h2><p>{taskState(t)} · {engineNames[t.downloader_id??'']??t.downloader_id}</p><TaskMeter task={t}/>
 {t.native_state&&<p className="task-meta">原生状态 {t.native_state}</p>}
 {t.queue_reason&&<p>{waitingNames[t.queue_reason]??t.queue_reason}</p>}
 {t.error&&<IssueMessage issue={t.error}/>}
 {t.status==='ready'?<p>{t.primary_file_id&&<><a className="button" href={`/api/v1/files/${t.primary_file_id}/content`}>取回文件</a> · </>}<Link to={`/files?task_id=${encodeURIComponent(id)}`}>查看成品</Link></p>:['cancelled','failed'].includes(t.status)?<button disabled={busy} onClick={()=>void mutate('retry')}>重试</button>:<button disabled={busy||t.status==='cancel_requested'} onClick={()=>void mutate('cancel')}>取消</button>}</>}
 {error!=null&&<ErrorMessage error={error}/>}</section>;
}

function Files({session}: {session:Session}) {
 const [search] = useSearchParams();
 return <FileList key={search.get('task_id') ?? ''} session={session} taskID={search.get('task_id') ?? ''} />;
}

function FileList({session, taskID}: {session:Session; taskID:string}) {
 const [cursor, setCursor] = useState('');
 const [ids, setIDs] = useState<string[]>([]);
 const [error, setError] = useState<unknown>();
 const [busy, setBusy] = useState(false);
 const submission = useRef({ body: '', key: '', inFlight: false });
 const navigate = useNavigate();
 const params = new URLSearchParams({ cursor, task_id: taskID });
 const quota=useQuery({queryKey:['quota'],queryFn:({signal})=>api<{remaining_bytes:string;quota_bytes:string}>('/api/v1/quota',{signal})});
 const client=useQueryClient();
 const [removeID,setRemoveID]=useState('');
 async function remove() {
  try { await api(`/api/v1/files/${removeID}`,{method:'DELETE',headers:{'X-CSRF-Token':session.csrf}});setRemoveID('');setIDs(list=>list.filter(id=>id!==removeID));void client.invalidateQueries({queryKey:['files']});void client.invalidateQueries({queryKey:['quota']}); }
  catch(problem){setError(problem);}
 }
 const files = useQuery({ queryKey: ['files', taskID, cursor], queryFn: ({signal}) => api<{items:FileItem[]; next_cursor?:string}>(`/api/v1/files?${params}`, {signal}) });
 async function archive() {
   if (submission.current.inFlight || ids.length === 0 || ids.length > 200) return;
   const body = JSON.stringify({file_ids: ids});
   if (submission.current.body !== body) submission.current = {body, key:crypto.randomUUID(), inFlight:false};
   submission.current.inFlight = true;
   setBusy(true);
   setError(undefined);
   try {
     const a = await api<{id:string}>('/api/v1/archives', { method:'POST', headers:{'X-CSRF-Token':session.csrf,'Idempotency-Key':submission.current.key}, body });
     navigate(`/archives/${a.id}`);
   } catch (problem) { setError(problem); }
   finally { submission.current.inFlight = false; setBusy(false); }
 }
 return <section className="panel wide"><h1>成品</h1>
 {quota.data&&<p className="task-meta">可用额度 {formatBytes(quota.data.remaining_bytes)} / {formatBytes(quota.data.quota_bytes)}</p>}
 {taskID && <p><Link to="/files">查看全部成品</Link> · <Link to={`/tasks/${encodeURIComponent(taskID)}`}>返回任务</Link></p>}
 {files.isError && <ErrorMessage error={files.error}/>}{files.isPending && <p role="status">正在读取成品…</p>}
 {files.data?.items.length === 0 && <p>暂无成品。</p>}{error != null && <ErrorMessage error={error}/>}
 <ul>{files.data?.items.map(f => <li key={f.id}><input aria-label={`选择 ${f.name}`} type="checkbox" checked={ids.includes(f.id)} disabled={busy || (ids.length >= 200 && !ids.includes(f.id))} onChange={e => setIDs(e.target.checked ? [...ids,f.id] : ids.filter(id => id !== f.id))}/><a href={`/api/v1/files/${f.id}/content`}>{f.name}</a> · {f.bytes} B · 到期 {new Date(f.expires_at).toLocaleString()} · <button type="button" className="secondary" onClick={()=>setRemoveID(f.id)}>删除</button></li>)}</ul>
 {cursor && <button onClick={() => setCursor('')}>返回第一页</button>}
 {files.data?.next_cursor && <button onClick={() => setCursor(files.data?.next_cursor ?? '')}>下一页</button>}
 {removeID&&<section className="trend-panel" aria-label="确认删除"><p>删除此成品？</p><button onClick={()=>void remove()}>确认删除</button> <button className="secondary" onClick={()=>setRemoveID('')}>取消</button></section>}
 <p role="status">已选 {ids.length} 个文件</p><button disabled={!ids.length || busy} onClick={() => setIDs([])}>清空选择</button>
 <button disabled={!ids.length || busy} onClick={() => void archive()}>{busy ? '正在提交…' : '创建 ZIP'}</button></section>;
}

type Archive={id:string;status:string;file_id?:string;expires_at?:string;error?:Issue};
function Archives({session}: {session:Session}){
 const id=useLocation().pathname.split('/')[2];
 const client=useQueryClient();
 const query=useQuery({queryKey:['archives',id],queryFn:async({signal})=>id?{items:[await api<Archive>(`/api/v1/archives/${id}`,{signal})]}:api<{items:Archive[]}>('/api/v1/archives',{signal}),refetchInterval:state=>id && state.state.data?.items.every(item=>['ready','failed','cancelled'].includes(item.status))?false:4000});
 const [error,setError]=useState<unknown>();
 async function cancel(id:string){try{await api(`/api/v1/archives/${id}/cancel`,{method:'POST',headers:{'X-CSRF-Token':session.csrf}});void client.invalidateQueries({queryKey:['archives']});}catch(problem){setError(problem);}}
 return <section className="panel wide"><h1>归档</h1>{query.isError&&<ErrorMessage error={query.error}/>}{error!=null&&<ErrorMessage error={error}/>}<ul>{query.data?.items.map(a=><li key={a.id}><Link to={`/archives/${a.id}`}>{a.id.slice(0,8)}</Link> · {stateNames[a.status]??a.status} {a.file_id&&<a href={`/api/v1/files/${a.file_id}/content`}>取回 ZIP</a>} {a.expires_at&&`· 到期 ${new Date(a.expires_at).toLocaleString()}`} {['queued','running'].includes(a.status)&&<button onClick={()=>void cancel(a.id)}>取消</button>}{a.error&&<IssueMessage issue={a.error}/>}</li>)}</ul>{query.data?.items.length===0&&<p>暂无归档。</p>}</section>;
}

type Policy = { quota_bytes:string; max_running:number; priority:number; downloaders:string[]|null; version:number };
type Profile = {id:string;display_name:string;role:string;disabled:boolean;bytes:string;running:number;reserved_bytes:string;download_speed_bps?:number;policy:Policy};
type Token = {id:string;label:string;created_at:number;expires_at:number;revoked_at:number|null};
type Overview = { sampled_at:string;alerts?:HostAlert[];traffic?:Fields;queue:Record<string,number>;storage:Record<string,string>;host:Record<string,unknown>;process:Record<string,unknown>;downloaders:{id:string;available:boolean;slots:number;configured_slots:number;running:number;queued:number;failed:number;ready:number;last_error?:Issue;telemetry_status:string;telemetry?:Record<string,unknown>}[] };
const indicators:Record<string,string>={queued:'排队',running:'运行',failed:'失败',persistent_used_bytes:'持久卷占用 B',persistent_budget_bytes:'持久卷预算 B',ssd_budget_bytes:'SSD 预算 B',reserved_bytes:'容量预留 B',staging_used_bytes:'SSD 暂存占用 B',raid_staging_budget_bytes:'RAID 暂存预算 B',raid_staging_used_bytes:'RAID 暂存占用 B',pid:'进程 ID',go_goroutines:'Go 协程',go_heap_bytes:'Go 堆 B',host_threads:'整机线程（内核调度实体）',process_threads:'FetchLane 进程线程',MemTotal_kib:'总内存 KiB',MemAvailable_kib:'可用内存 KiB',receive_bytes:'接收字节数',send_bytes:'发送字节数',cpu_status:'CPU 采集',memory_status:'内存采集',network_status:'网络采集',cpu_ticks:'CPU 累计时钟计数',cpu_percent:'CPU 利用率 %',cpu_cores:'CPU 使用核数',memory_bytes:'运行内存 B',pids:'cgroup 进程及线程',process_count:'进程数',receive_bytes_per_second:'下行 B/s',send_bytes_per_second:'上行 B/s',status:'状态',source:'来源',reason:'原因',sampled_at:'采集时间',disk_used_bytes:'已用 B',disk_available_bytes:'可用 B',disk_read_bytes_per_second:'读 B/s',disk_write_bytes_per_second:'写 B/s',disk_read_latency_ms:'读延迟 ms',disk_write_latency_ms:'写延迟 ms',disk_capacity_bytes:'容量 B',mounted:'已挂载',io_wait_percent:'I/O 等待 %',logical_cores_percent:'逻辑核利用率 %',memory_used_kib:'内存已用 KiB',SwapTotal_kib:'Swap 总量 KiB',SwapFree_kib:'Swap 可用 KiB',pids_limit:'PID 上限',cpu_limit_cores:'CPU 配额（核）',oom_events:'OOM 事件',retrieved_bytes:'应用累计取回 B',archive_bytes:'应用累计 ZIP 取回 B',retrieved_bytes_per_second:'应用取回 B/s',archive_bytes_per_second:'ZIP 取回 B/s',source_bytes_per_second:'源站吞吐 B/s',p2p_upload_bytes_per_second:'P2P 上传 B/s'};
function DashboardFields({fields}: {fields:Record<string,unknown>}) {
 const status=fields.field_status as Record<string,string>|undefined;
 return <dl>{Object.entries(fields).filter(([key])=>key!=='field_status').map(([key,value])=>{
 const text=value==null||value==='missing'?'未采集':value==='available'?'可用':value==='stale'?'过期':typeof value==='boolean'?(value?'是':'否'):typeof value==='object'&&value!==null?Object.entries(value).map(([k,v])=>`${k} ${typeof v==='number'?v.toFixed(1):v}`).join(' · '):typeof value==='number'?new Intl.NumberFormat('zh-CN',{maximumFractionDigits:2}).format(value):String(value);
 return <div key={key}><dt>{indicators[key]??key}</dt><dd>{text}{status?.[key]==='stale'?'（已过期）':''}</dd></div>;
 })}</dl>;
}

function Admin({session}: {session:Session}){
 const location=useLocation();
 const client=useQueryClient();
 const [status,setStatus]=useState('');
 const [backend,setBackend]=useState('');
 const [owner,setOwner]=useState(new URLSearchParams(location.search).get('user')??'');
 const [cursor,setCursor]=useState('');
 const admin=session.user.role==='admin';
 const tab=location.pathname.split('/')[2]??'';
 const userId=location.pathname.split('/')[3];
 const query=useQuery({queryKey:['overview'],queryFn:({signal})=>api<Overview>('/api/v1/admin/overview',{signal}),enabled:admin&&(!tab||tab==='downloaders'),refetchInterval:5000});
 const users=useQuery({queryKey:['admin-users'],queryFn:({signal})=>api<{items:Profile[]}>('/api/v1/admin/users',{signal}),enabled:admin&&tab==='users'&&!userId});
 const queue=useQuery({queryKey:['admin-queue',status,backend,owner,cursor],queryFn:({signal})=>api<{items:Task[];next_cursor:string}>(`/api/v1/admin/queue?${new URLSearchParams({status,backend,user:owner,cursor})}`,{signal}),enabled:admin&&tab==='queue',refetchInterval:5000});
 const policy=useQuery({queryKey:['admin-selection'],queryFn:({signal})=>api<{source_policy:string;strategies:string[]}>('/api/v1/admin/selection',{signal}),enabled:admin&&tab==='downloaders'});
 if(!admin)return <section className="panel"><h1>管理</h1><p role="alert">需要管理员权限。</p></section>;
 return <section className="panel wide"><h1>管理总览</h1><nav aria-label="管理区"><NavLink to="/admin" end>资源</NavLink><NavLink to="/admin/downloaders">下载器</NavLink><NavLink to="/admin/queue">任务</NavLink><NavLink to="/admin/users">用户</NavLink><NavLink to="/admin/storage">存储</NavLink><NavLink to="/admin/audit">审计</NavLink></nav>
 {((!tab||tab==='downloaders')&&query.isError)&&<ErrorMessage error={query.error}/>}
 {((!tab||tab==='downloaders')&&query.isPending)&&<p role="status">正在读取管理数据…</p>}
 {tab==='queue'&&(queue.isPending?<p role="status">正在读取队列…</p>:queue.data?.items.length===0&&<p>暂无任务。</p>)}
 {tab==='users'&&!userId&&(users.isPending?<p role="status">正在读取用户…</p>:users.data?.items.length===0&&<p>暂无用户。</p>)}
 {!tab&&query.data&&<><p className="task-meta">采集于 {new Date(query.data.sampled_at).toLocaleString()}</p>
 {query.data.alerts?.map(item=><p role="alert" key={`${item.code}-${item.object}`}><strong>{item.object}</strong> · {item.action}</p>)}
 <ResourceHistory downloaders={query.data.downloaders.map(item=>item.id)}/>
 <div className="metrics"><section><h2>队列</h2><DashboardFields fields={query.data.queue}/></section><section><h2>存储</h2><DashboardFields fields={query.data.storage}/></section><section><h2>主机</h2><DashboardFields fields={query.data.host}/></section><section><h2>应用进程</h2><DashboardFields fields={query.data.process}/></section>{query.data.traffic&&<section><h2>业务流量</h2><DashboardFields fields={query.data.traffic}/></section>}</div></>}
 {tab==='downloaders'&&<>{policy.data&&<p className="task-meta">来源策略 {policy.data.source_policy==='protocol_only'?'按下载器支持的协议识别':policy.data.source_policy} · 手选固定引擎，智能按能力、近期失败和吞吐选择</p>}
 <ul className="record-list">{query.data?.downloaders.map(item=><li key={item.id}><h2>{engineNames[item.id]??item.id}</h2><p>{item.available?'已启用':'暂不可用'} · 使用 {item.running}/{item.slots} 槽 · 排队 {item.queued} · 已完成 {item.ready} · 失败 {item.failed}</p>
 {item.last_error&&<IssueMessage issue={item.last_error}/>} {item.telemetry&&<DashboardFields fields={item.telemetry}/>}
 {item.available&&<SlotForm key={`${item.id}-${item.slots}`} id={item.id} slots={item.slots} capacity={item.configured_slots} session={session} onSaved={()=>void client.invalidateQueries({queryKey:['overview']})}/>}</li>)}</ul></>}
 {tab==='queue'&&<><div className="filter-bar"><label>任务状态<select value={status} onChange={e=>{setStatus(e.target.value);setCursor('')}}><option value="">全部</option>{Object.entries(stateNames).map(([id,text])=><option value={id} key={id}>{text}</option>)}</select></label>
 <label>后端<select value={backend} onChange={e=>{setBackend(e.target.value);setCursor('')}}><option value="">全部</option>{Object.entries(engineNames).map(([id,text])=><option value={id} key={id}>{text}</option>)}</select></label><label>用户 ID<input value={owner} onChange={e=>{setOwner(e.target.value);setCursor('')}}/></label></div>
 {queue.isError?<ErrorMessage error={queue.error}/>:<ul className="record-list">{queue.data?.items.map(t=><li key={t.id}><Link to={`/admin/tasks/${t.id}`}>{t.title||t.id}</Link> · {taskState(t)} · {t.downloader_id}<TaskMeter task={t}/>{t.error&&<IssueMessage issue={t.error}/>}</li>)}</ul>}
 {cursor&&<button className="secondary" onClick={()=>setCursor('')}>返回第一页</button>}{queue.data?.next_cursor&&<button className="secondary" onClick={()=>setCursor(queue.data?.next_cursor??'')}>下一页</button>}</>}
 {tab==='tasks'&&userId&&<AdminTaskDetail id={userId}/>}
 {tab==='storage'&&<AdminStorage showFields={fields=><DashboardFields fields={fields}/>}/>}
 {tab==='audit'&&<AdminAudit/>}
 {tab==='users'&&(userId?<UserSettings key={userId} session={session} id={userId}/>:users.isError?<ErrorMessage error={users.error}/>:<ul>{users.data?.items.map(u=><li key={u.id}><Link to={`/admin/users/${u.id}`}>{u.display_name}</Link> · {u.role} · {u.bytes} B</li>)}</ul>)}
 </section>;
}

function UserSettings({session,id}: {session:Session;id:string}){
 const client=useQueryClient();
 const [error,setError]=useState<unknown>();
 const [token,setToken]=useState<{id:string;token:string}>();
 const [busy,setBusy]=useState(false);
 const [feedback,setFeedback]=useState('');
 const user=useQuery({queryKey:['admin-user',id],queryFn:({signal})=>api<Profile>(`/api/v1/admin/users/${id}`,{signal})});
 const route=`/api/v1/admin/users/${id}/tokens`;
 const tokens=useQuery({queryKey:['tokens',id],queryFn:({signal})=>api<{items:Token[]}>(route,{signal})});
 async function action(method:string,url:string,body?:unknown){
  if(busy)return;
  setBusy(true);setError(undefined);setFeedback('');
  try{
   if(url===route&&method==='POST')setToken(await api<{id:string;token:string}>(url,{method,headers:{'X-CSRF-Token':session.csrf},body:JSON.stringify(body)}));
   else await api(url,{method,headers:{'X-CSRF-Token':session.csrf},body:body?JSON.stringify(body):undefined});
   await Promise.all([client.invalidateQueries({queryKey:['admin-user',id]}),client.invalidateQueries({queryKey:['admin-users']}),client.invalidateQueries({queryKey:['tokens',id]})]);
   if(method==='PATCH')setFeedback('策略已保存。');
  } catch(problem){
   setError(problem);
   if(method==='PATCH'&&problem instanceof ApiError&&problem.status===409) {
    await client.invalidateQueries({queryKey:['admin-user',id]});
    setFeedback('已重新读取策略，请核对后重试。');
   }
  } finally{setBusy(false);}
 }
 function exportToken(){
  if(!token)return;
  const url=URL.createObjectURL(new Blob([JSON.stringify(token,null,2)],{type:'application/json'}));
  const link=document.createElement('a');link.href=url;link.download='fetchlane-token.json';link.click();setTimeout(()=>URL.revokeObjectURL(url),1000);
 }
 if(user.isError)return <ErrorMessage error={user.error}/>;
 if(!user.data)return <p>正在读取用户…</p>;
 const {policy}=user.data;
 return <><h2>{user.data.display_name}</h2><p>用量 {formatBytes(user.data.bytes)} · 预留 {formatBytes(user.data.reserved_bytes)} · 运行 {user.data.running}/{policy.max_running} · 已采集下行 {user.data.download_speed_bps==null?'未提供':`${formatBytes(user.data.download_speed_bps)}/s`}</p>{error!=null&&<ErrorMessage error={error}/>} {feedback&&<p role="status">{feedback}</p>}
 <form key={policy.version} onSubmit={e=>{e.preventDefault();const f=new FormData(e.currentTarget);const entries=String(f.get('engines')).trim();void action('PATCH',`/api/v1/admin/users/${id}/policy`,{quota_bytes:f.get('quota'),max_running:Number(f.get('concurrency')),priority:Number(f.get('priority')),downloaders:f.get('engine_policy')==='all'?null:entries.split(',').map(v=>v.trim()).filter(Boolean),version:policy.version});}}>
 <label>配额（字节）<input name="quota" inputMode="numeric" defaultValue={policy.quota_bytes} required/></label><label>运行任务上限<input name="concurrency" type="number" min="1" defaultValue={policy.max_running} required/></label>
 <label>优先级<input name="priority" type="number" min="0" max="100" defaultValue={policy.priority} required/></label><label>下载器权限<select name="engine_policy" defaultValue={policy.downloaders===null?'all':'selected'}><option value="all">允许全部</option><option value="selected">仅允许所列下载器</option></select></label><label>允许的下载器 ID（逗号分隔）<input name="engines" defaultValue={policy.downloaders?.join(',')??''}/></label><button disabled={busy}>{busy?'正在保存…':'保存策略'}</button></form>
 <div className="compose-tools"><Link to={`/admin/queue?user=${id}`}>查看用户任务</Link><button className="secondary" disabled={busy||session.user.id===id} onClick={()=>void action('PATCH',`/api/v1/admin/users/${id}/status`,{disabled:!user.data.disabled})}>{user.data.disabled?'重新启用账号':'停用账号'}</button></div>
 <h2>API Token</h2><form onSubmit={e=>{e.preventDefault();const f=new FormData(e.currentTarget);void action('POST',route,{label:f.get('label'),days:Number(f.get('days')),scopes:f.getAll('scope')});}}><label>用途<input name="label" required maxLength={100}/></label><label>有效期（天）<input name="days" type="number" min="1" max="90" defaultValue="30" required/></label><TokenScopes/><button disabled={busy}>签发</button></form>
 {token&&<div role="region" aria-label="一次性 Token"><p>请在关闭前保存 Token。</p><input aria-label="Token 明文" readOnly value={token.token}/><button onClick={exportToken}>导出 JSON</button> <button onClick={()=>setToken(undefined)}>关闭</button></div>}
 {tokens.isError&&<ErrorMessage error={tokens.error}/>}<ul>{tokens.data?.items.map(t=><li key={t.id}>{t.label} · {new Date(t.expires_at*1000).toLocaleDateString()} · {t.revoked_at?'已撤销':<button disabled={busy} onClick={()=>void action('DELETE',`${route}/${t.id}`)}>撤销</button>}</li>)}</ul></>;
}
