import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useRef, useState, type FormEvent } from 'react';
import { Link, useLocation, useNavigate, useSearchParams } from 'react-router';
import type { components } from '../api/generated';
import { ApiError, api, type Issue, type Session } from '../api/client';
import { ErrorMessage, IssueMessage } from '../app/App';

type Engine = components['schemas']['Downloader'];
type Parameter = components['schemas']['DownloaderParameter'];
const parameterNames: Record<string,string> = {split:'分片并发数',connections_per_server:'单服务器连接数',min_split_bytes:'最小分片字节数',max_download_bytes_per_second:'下载限速（0 为不限速）',connect_timeout_seconds:'连接超时（秒）',transfer_timeout_seconds:'传输超时（秒）',max_tries:'最大尝试次数',resume:'断点续传'};
type Task = { id: string; status: string; progress: number; created_at: string; downloader_id?: string; queue_reason?: string; error?: Issue };
type FileItem = components['schemas']['File'];
const stateNames: Record<string,string> = { queued:'排队',dispatching:'派发中',running:'下载中',reconciling:'待对账',finalizing:'移交中',ready:'已完成',failed:'失败',cancel_requested:'取消中',cancelled:'已取消' };
const waitingNames: Record<string,string> = {user_quota:'用户配额不足',platform_concurrency:'平台并发已满',user_concurrency:'用户并发已满',ssd_watermark:'SSD 到达水位',ssd_budget:'SSD 暂存预算不足',raid_budget:'RAID 暂存预算不足',raid_unavailable:'下载器未接入 RAID 暂存',persistent_budget:'持久卷预算不足',downloader_capacity:'下载器槽位已满',no_eligible_downloader:'没有可用后端',storage_unavailable:'存储卷不可用'};
const sourceNames: Record<string,string> = { url:'URL',baidu_path:'百度网盘路径',baidu_file_id:'百度网盘文件 ID',baidu_share:'百度分享链接' };
const engineNames: Record<string,string> = { xunlei:'迅雷',baidu:'百度网盘',aria2:'aria2',fixture:'测试下载器' };

export function Workspace({session}: {session:Session}) {
 const {pathname}=useLocation();
 return <div className="workspace"><nav aria-label="工作区">
   <Link to="/tasks">任务</Link><Link to="/files">成品</Link><Link to="/archives">归档</Link>
   {session.user.role==='admin' && <Link to="/admin">管理</Link>}
 </nav>
 {pathname==='/tasks/new' ? <NewTask session={session}/> : pathname.startsWith('/tasks/') ? <TaskDetail key={pathname} session={session} id={pathname.slice(7)}/> : pathname==='/files' ? <Files session={session}/> : pathname.startsWith('/archives') ? <Archives session={session}/> : pathname.startsWith('/admin') ? <Admin session={session}/> : <TaskList/>}
 </div>;
}

function NewTask({session}: {session:Session}) {
 const navigate=useNavigate();
 const capabilities=useQuery({queryKey:['downloaders'],queryFn:({signal})=>api<{items:Engine[]}>('/api/v1/downloaders',{signal})});
 const [kind,setKind]=useState('url');
 const [engine,setEngine]=useState('');
 const [source,setSource]=useState('');
 const [settings,setSettings]=useState<Record<string,string>>({});
 const [pending,setPending]=useState(false);
 const [error,setError]=useState<unknown>();
 const previous=useRef({encoded:'',key:''});
 const engines=capabilities.data?.items??[];
 const protocol = kind === 'url' ? /^(https?):/i.exec(source)?.[1].toLowerCase() : kind;
 const validURL = kind !== 'url' || !source || (protocol !== undefined && URL.canParse(source));
 const active = engines.filter(item => item.available && item.source_kinds.includes(kind) && (!protocol || item.protocols.includes(protocol)));
 const selected = engine ? active.filter(item => item.id === engine) : active;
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
 async function submit(event:FormEvent<HTMLFormElement>) {
  event.preventDefault();
  if (pending || !validURL || eligible.length === 0) return;
  const values=new FormData(event.currentTarget);
  const value=values.get('source');
  const extraction=values.get('code');
  const field=kind==='baidu_path'?'path':kind==='baidu_file_id'?'file_id':'url';
  const options=Object.fromEntries(explicit.map(([name,value])=>[name,parameters.find(p=>p.name===name)?.type==='boolean'?value==='true':Number(value)]));
  const encoded=JSON.stringify({...(explicit.length?{options}:{}),source:{kind,[field]:value,...(kind==='baidu_share'&&extraction?{extraction_code:extraction}:{})},selection:engine?{mode:'manual',downloader_id:engine}:{mode:'smart'}});
  if(previous.current.encoded!==encoded) previous.current={encoded,key:crypto.randomUUID()};
  setPending(true);setError(undefined);
  try {const task=await api<Task>('/api/v1/tasks',{method:'POST',headers:{'X-CSRF-Token':session.csrf,'Idempotency-Key':previous.current.key},body:encoded});navigate(`/tasks/${task.id}`);}
  catch(problem){setError(problem);}
  finally{setPending(false);}
 }
 return <section className="panel"><h1>提交下载</h1>
 <ul aria-label="下载器状态">{engines.map(item=><li key={item.id}>{engineNames[item.id]??item.id} · {item.available?'可用':'暂不可用'}{item.available && item.parameter_mode==='engine_managed'?' · 参数由引擎管理':''}</li>)}</ul>
 {capabilities.isError&&<ErrorMessage error={capabilities.error}/>}
 <form onSubmit={submit}>
 <label>来源类型<select value={kind} onChange={e=>{setKind(e.target.value);setEngine('');setSource('');setSettings({})}}>{Object.entries(sourceNames).map(([id,label])=><option key={id} value={id}>{label}</option>)}</select></label>
 <label>{sourceNames[kind]}<input name="source" required autoComplete="off" value={source} onChange={e=>setSource(e.target.value)}/></label>
 {kind==='baidu_share'&&<label>提取码<input name="code" autoComplete="off"/></label>}
 <label>下载器<select value={engine} onChange={e=>{setEngine(e.target.value);setSettings({});}}><option value="">智能选择</option>{active.map(item=><option value={item.id} key={item.id}>{engineNames[item.id]??item.id}</option>)}</select></label>
 {!capabilities.isPending && active.length===0 && <p>此类来源暂无可用下载器。</p>}
 {parameters.length>0&&<fieldset><legend>可选下载参数</legend>{parameters.map(p=><label key={p.name}>{parameterNames[p.name]??p.label}
   {p.type==='boolean'?<select value={settings[p.name]??''} onChange={e=>setSettings({...settings,[p.name]:e.target.value})}><option value="">使用引擎默认</option><option value="true">启用</option><option value="false">关闭</option></select>:<input type="number" step="1" min={p.minimum} max={p.maximum} value={settings[p.name]??''} placeholder="使用引擎默认" onChange={e=>setSettings({...settings,[p.name]:e.target.value})}/>}
 </label>)}</fieldset>}
 {explicit.length>0&&eligible.length===0&&<p role="alert">当前协议与参数组合没有可用下载器。</p>}
 {!engine&&explicit.length>0&&eligible.length>0&&<p>符合参数的下载器：{eligible.map(item=>engineNames[item.id]??item.id).join('、')}</p>}
 {!validURL&&<p role="alert">请输入 HTTP 或 HTTPS 下载地址。</p>}
 <button disabled={pending||!validURL||eligible.length===0}>提交</button>
 </form>{error!=null&&<ErrorMessage error={error}/>}</section>;
}

function TaskList(){
 const [cursor,setCursor]=useState('');
 const [status,setStatus]=useState('');
 const query=useQuery({queryKey:['tasks',cursor,status],queryFn:({signal})=>api<{items:Task[];next_cursor:string}>(`/api/v1/tasks?${new URLSearchParams({cursor,status})}`,{signal}),refetchInterval:5000});
 return <section className="panel wide"><h1>下载任务</h1><Link className="button" to="/tasks/new">提交下载</Link>
 <label>状态<select value={status} onChange={e=>{setStatus(e.target.value);setCursor('')}}><option value="">全部</option>{Object.entries(stateNames).map(([id,label])=><option key={id} value={id}>{label}</option>)}</select></label>
 {query.isPending&&<p>正在读取任务…</p>}{query.isError&&<ErrorMessage error={query.error}/>}
 {query.data?.items.length===0&&<p>暂无任务。</p>}
 <ul>{query.data?.items.map(t=><li key={t.id}><Link to={`/tasks/${t.id}`}>{t.id.slice(0,8)}</Link> · {stateNames[t.status]??t.status} · {t.progress}% {t.queue_reason&&`· ${waitingNames[t.queue_reason]??t.queue_reason}`} · {new Date(t.created_at).toLocaleString()}</li>)}</ul>
 {cursor&&<button onClick={()=>setCursor('')}>返回第一页</button>}{query.data?.next_cursor&&<button onClick={()=>setCursor(query.data.next_cursor)}>下一页</button>}</section>;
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
 {t&&<><p>{stateNames[t.status]??t.status} · {engineNames[t.downloader_id??'']??t.downloader_id}</p><progress aria-label="下载进度" value={t.progress} max="100"/>
 {t.queue_reason&&<p>{waitingNames[t.queue_reason]??t.queue_reason}</p>}
 {t.error&&<IssueMessage issue={t.error}/>}
 {t.status==='ready'?<p><Link to={`/files?task_id=${encodeURIComponent(id)}`}>查看成品</Link></p>:['cancelled','failed'].includes(t.status)?<button disabled={busy} onClick={()=>void mutate('retry')}>重试</button>:<button disabled={busy||t.status==='cancel_requested'} onClick={()=>void mutate('cancel')}>取消</button>}</>}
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
 {taskID && <p><Link to="/files">查看全部成品</Link> · <Link to={`/tasks/${encodeURIComponent(taskID)}`}>返回任务</Link></p>}
 {files.isError && <ErrorMessage error={files.error}/>}{files.isPending && <p role="status">正在读取成品…</p>}
 {files.data?.items.length === 0 && <p>暂无成品。</p>}{error != null && <ErrorMessage error={error}/>}
 <ul>{files.data?.items.map(f => <li key={f.id}><input aria-label={`选择 ${f.name}`} type="checkbox" checked={ids.includes(f.id)} disabled={busy || (ids.length >= 200 && !ids.includes(f.id))} onChange={e => setIDs(e.target.checked ? [...ids,f.id] : ids.filter(id => id !== f.id))}/><a href={`/api/v1/files/${f.id}/content`}>{f.name}</a> · {f.bytes} B · 到期 {new Date(f.expires_at).toLocaleString()}</li>)}</ul>
 {cursor && <button onClick={() => setCursor('')}>返回第一页</button>}
 {files.data?.next_cursor && <button onClick={() => setCursor(files.data?.next_cursor ?? '')}>下一页</button>}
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
type Profile = {id:string;display_name:string;role:string;disabled:boolean;bytes:string;policy:Policy};
type Token = {id:string;label:string;created_at:number;expires_at:number;revoked_at:number|null};
type Overview = { sampled_at:string;queue:Record<string,number>;storage:Record<string,string>;host:Record<string,unknown>;process:Record<string,unknown>;downloaders:{id:string;available:boolean;slots:number;running:number;telemetry_status:string;telemetry?:Record<string,unknown>}[] };
const indicators:Record<string,string>={queued:'排队',running:'运行',failed:'失败',persistent_used_bytes:'持久卷占用 B',persistent_budget_bytes:'持久卷预算 B',ssd_budget_bytes:'SSD 预算 B',reserved_bytes:'容量预留 B',staging_used_bytes:'SSD 暂存占用 B',raid_staging_budget_bytes:'RAID 暂存预算 B',raid_staging_used_bytes:'RAID 暂存占用 B',pid:'进程 ID',go_goroutines:'Go 协程',go_heap_bytes:'Go 堆 B',host_threads:'整机线程（内核调度实体）',process_threads:'FetchLane 进程线程',MemTotal_kib:'总内存 KiB',MemAvailable_kib:'可用内存 KiB',receive_bytes:'接收字节数',send_bytes:'发送字节数',cpu_status:'CPU 采集',memory_status:'内存采集',network_status:'网络采集',cpu_ticks:'CPU 累计时钟计数',cpu_percent:'CPU 利用率 %',cpu_cores:'CPU 使用核数',memory_bytes:'运行内存 B',pids:'cgroup 进程及线程',process_count:'进程数',receive_bytes_per_second:'下行 B/s',send_bytes_per_second:'上行 B/s',status:'状态',source:'来源',reason:'原因',sampled_at:'采集时间'};
function DashboardFields({fields}: {fields:Record<string,unknown>}) {
 const status=fields.field_status as Record<string,string>|undefined;
 return <dl>{Object.entries(fields).filter(([key])=>key!=='field_status').map(([key,value])=>{
 const text=value==null||value==='missing'?'未采集':value==='available'?'可用':value==='stale'?'过期':Array.isArray(value)?value.join(' / '):String(value);
 return <div key={key}><dt>{indicators[key]??key}</dt><dd>{text}{status?.[key]==='stale'?'（已过期）':''}</dd></div>;
 })}</dl>;
}

function Admin({session}: {session:Session}){
 const location=useLocation();
 const admin=session.user.role==='admin';
 const tab=location.pathname.split('/')[2]??'';
 const userId=location.pathname.split('/')[3];
 const query=useQuery({queryKey:['overview'],queryFn:({signal})=>api<Overview>('/api/v1/admin/overview',{signal}),enabled:admin&&(!tab||tab==='downloaders'),refetchInterval:5000});
 const users=useQuery({queryKey:['admin-users'],queryFn:({signal})=>api<{items:Profile[]}>('/api/v1/admin/users',{signal}),enabled:admin&&tab==='users'&&!userId});
 const queue=useQuery({queryKey:['admin-queue'],queryFn:({signal})=>api<{items:Task[]}>('/api/v1/admin/queue',{signal}),enabled:admin&&tab==='queue',refetchInterval:5000});
 if(!admin)return <section className="panel"><h1>管理</h1><p role="alert">需要管理员权限。</p></section>;
 return <section className="panel wide"><h1>管理总览</h1><nav aria-label="管理区"><Link to="/admin">资源</Link><Link to="/admin/downloaders">下载器</Link><Link to="/admin/queue">队列</Link><Link to="/admin/users">用户</Link></nav>
 {((!tab||tab==='downloaders')&&query.isError)&&<ErrorMessage error={query.error}/>}
 {((!tab||tab==='downloaders')&&query.isPending)&&<p role="status">正在读取管理数据…</p>}
 {tab==='queue'&&(queue.isPending?<p role="status">正在读取队列…</p>:queue.data?.items.length===0&&<p>暂无任务。</p>)}
 {tab==='users'&&!userId&&(users.isPending?<p role="status">正在读取用户…</p>:users.data?.items.length===0&&<p>暂无用户。</p>)}
 {!tab&&query.data&&<><p>采集于 {new Date(query.data.sampled_at).toLocaleString()}</p><div className="metrics"><section><h2>队列</h2><DashboardFields fields={query.data.queue}/></section><section><h2>存储</h2><DashboardFields fields={query.data.storage}/></section><section><h2>主机</h2><DashboardFields fields={query.data.host}/></section><section><h2>应用进程</h2><DashboardFields fields={query.data.process}/></section></div></>}
 {tab==='downloaders'&&<ul>{query.data?.downloaders.map(item=><li key={item.id}>{engineNames[item.id]??item.id} · {item.available?'已启用':'暂不可用'} · {item.running}/{item.slots} · {item.telemetry_status==='missing'?'细分指标未采集':item.telemetry_status==='stale'?'采集过期':'已采集'}{item.telemetry&&<DashboardFields fields={item.telemetry}/>}</li>)}</ul>}
 {tab==='queue'&&(queue.isError?<ErrorMessage error={queue.error}/>:<ul>{queue.data?.items.map(t=><li key={t.id}><strong>{t.id.slice(0,8)}</strong> · {stateNames[t.status]??t.status} · {t.downloader_id} {t.queue_reason&&<p>{waitingNames[t.queue_reason]??t.queue_reason}</p>}
 {t.error&&<IssueMessage issue={t.error}/>}</li>)}</ul>)}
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
 return <><h2>{user.data.display_name}</h2><p>用量 {user.data.bytes} B</p>{error!=null&&<ErrorMessage error={error}/>} {feedback&&<p role="status">{feedback}</p>}
 <form key={policy.version} onSubmit={e=>{e.preventDefault();const f=new FormData(e.currentTarget);const entries=String(f.get('engines')).trim();void action('PATCH',`/api/v1/admin/users/${id}/policy`,{quota_bytes:f.get('quota'),max_running:Number(f.get('concurrency')),priority:Number(f.get('priority')),downloaders:f.get('engine_policy')==='all'?null:entries.split(',').map(v=>v.trim()).filter(Boolean),version:policy.version});}}>
 <label>配额（字节）<input name="quota" inputMode="numeric" defaultValue={policy.quota_bytes} required/></label><label>运行任务上限<input name="concurrency" type="number" min="1" defaultValue={policy.max_running} required/></label>
 <label>优先级<input name="priority" type="number" min="0" max="100" defaultValue={policy.priority} required/></label><label>下载器权限<select name="engine_policy" defaultValue={policy.downloaders===null?'all':'selected'}><option value="all">允许全部</option><option value="selected">仅允许所列下载器</option></select></label><label>允许的下载器 ID（逗号分隔）<input name="engines" defaultValue={policy.downloaders?.join(',')??''}/></label><button disabled={busy}>{busy?'正在保存…':'保存策略'}</button></form>
 <h2>API Token</h2><form onSubmit={e=>{e.preventDefault();const f=new FormData(e.currentTarget);void action('POST',route,{label:f.get('label'),days:Number(f.get('days'))});}}><label>用途<input name="label" required maxLength={100}/></label><label>有效期（天）<input name="days" type="number" min="1" max="90" defaultValue="30" required/></label><button disabled={busy}>签发</button></form>
 {token&&<div role="region" aria-label="一次性 Token"><p>请在关闭前保存 Token。</p><input aria-label="Token 明文" readOnly value={token.token}/><button onClick={exportToken}>导出 JSON</button> <button onClick={()=>setToken(undefined)}>关闭</button></div>}
 {tokens.isError&&<ErrorMessage error={tokens.error}/>}<ul>{tokens.data?.items.map(t=><li key={t.id}>{t.label} · {new Date(t.expires_at*1000).toLocaleDateString()} · {t.revoked_at?'已撤销':<button disabled={busy} onClick={()=>void action('DELETE',`${route}/${t.id}`)}>撤销</button>}</li>)}</ul></>;
}
