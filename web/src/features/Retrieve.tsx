import { useState } from 'react';

export function Retrieve({
  id,
  zip = false,
  primary = false,
}: {
  id: string;
  zip?: boolean;
  primary?: boolean;
}) {
  const [requested, setRequested] = useState(false);
  return (
    <span className="retrieve">
      <a
        download
        className={primary ? 'button' : 'button secondary'}
        href={`/api/v1/files/${id}/content`}
        onClick={() => setRequested(true)}
      >
        {zip ? '下载 ZIP' : '下载到本机'}
      </a>
      {requested && <span role="status">已请求下载，请在浏览器下载列表查看保存结果。</span>}
    </span>
  );
}
