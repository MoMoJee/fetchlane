import type { ReactNode } from 'react';

type IconName =
  | 'plane'
  | 'inbox'
  | 'folder'
  | 'box'
  | 'gear'
  | 'key'
  | 'link'
  | 'upload'
  | 'sliders'
  | 'search'
  | 'drive'
  | 'file'
  | 'video'
  | 'photo'
  | 'zip'
  | 'refresh';
export function Icon({ name }: { name: IconName }) {
  return <img className="icon" src={`/assets/art/${name}.webp`} alt="" width="24" height="24" />;
}
export function FileIcon({ name }: { name: string }) {
  const kind = /\.(zip|7z|rar|gz|tar|xz)$/i.test(name)
    ? 'zip'
    : /\.(mp4|mov|avi|mkv|webm)$/i.test(name)
      ? 'video'
      : /\.(png|webp|jpe?g|gif|svg)$/i.test(name)
        ? 'photo'
        : 'file';
  return <Icon name={kind} />;
}
export function Empty({ icon, title, children }: { icon: IconName; title: string; children: ReactNode }) {
  return (
    <div className="empty">
      <Icon name={icon} />
      <h3>{title}</h3>
      {children}
    </div>
  );
}
export function Brand() {
  return (
    <span className="brand">
      <Icon name="plane" />
      荟下载 <span>FetchLane</span>
    </span>
  );
}
export function Courier() {
  return <img className="courier" src="/assets/art/courier.webp" alt="" width="800" height="533" />;
}
