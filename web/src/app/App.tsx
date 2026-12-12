import { useQuery } from '@tanstack/react-query';
import { Link, Navigate, Route, Routes } from 'react-router';
import { readBuild } from '../api/client';

function Login() {
  const build = useQuery({ queryKey: ['build'], queryFn: ({ signal }) => readBuild(signal) });
  return (
    <section className="panel" aria-labelledby="title">
      <h1 id="title">登录 FetchLane</h1>
      <p>账号登录正在接入。</p>
      <p role="status">
        {build.isPending ? '正在连接服务…' : build.isError ? '暂时无法获取服务版本' : `版本 ${build.data.version}`}
      </p>
    </section>
  );
}

export function App() {
  return (
    <>
      <header><Link to="/">FetchLane <span>荟下载</span></Link></header>
      <main>
        <Routes>
          <Route path="/" element={<Navigate to="/login" replace />} />
          <Route path="/login" element={<Login />} />
          <Route path="*" element={<section className="panel"><h1>页面未找到</h1><Link to="/login">返回登录</Link></section>} />
        </Routes>
      </main>
    </>
  );
}
