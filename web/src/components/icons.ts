// 内联 SVG 图标表：AppIcon 负责渲染，其它组件只引用名称。
export type IconName =
  | 'home'
  | 'plus'
  | 'restore'
  | 'logs'
  | 'settings'
  | 'info'
  | 'search'
  | 'refresh'
  | 'play'
  | 'stop'
  | 'edit'
  | 'trash'
  | 'chevron-down'
  | 'check'
  | 'check-circle'
  | 'alert'
  | 'x-circle'
  | 'clock'
  | 'loader'
  | 'menu'
  | 'close'
  | 'folder'
  | 'database'
  | 'shield'
  | 'external'
  | 'server'
  | 'calendar'
  | 'archive'
  | 'download'
  | 'upload'
  | 'arrow-left'
  | 'sun'
  | 'moon'
  | 'bell'
  | 'pulse'
  | 'file'

export const ICON_PATHS: Record<IconName, string[]> = {
  home: ['M4 10.5 12 4l8 6.5', 'M6 9.5V20h12V9.5'],
  plus: ['M12 5v14', 'M5 12h14'],
  restore: [
    'M3 12a9 9 0 1 0 9-9 9.75 9.75 0 0 0-6.74 2.74L3 8',
    'M3 3v5h5',
    'M12 7v5l4 2',
  ],
  logs: ['M6 3h9l3 3v15H6z', 'M9 8h3', 'M9 12h6', 'M9 16h6'],
  settings: ['M4 7h16', 'M4 12h16', 'M4 17h16', 'M8 4v6', 'M16 9v6', 'M10 14v6'],
  info: ['M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18z', 'M12 11v5', 'M12 8h.01'],
  search: ['M11 19a8 8 0 1 0 0-16 8 8 0 0 0 0 16z', 'M21 21l-4.3-4.3'],
  refresh: ['M20 11a8 8 0 1 0-2.3 6.7', 'M20 4v7h-7'],
  play: ['M8 5v14l11-7z'],
  stop: ['M6 6h12v12H6z'],
  edit: ['M4 20h4L19 9l-4-4L4 16v4z', 'M13.5 6.5l4 4'],
  trash: ['M4 7h16', 'M9 7V5h6v2', 'M6 7l1 14h10l1-14', 'M10 11v6', 'M14 11v6'],
  'chevron-down': ['M6 9l6 6 6-6'],
  check: ['M5 13l4 4L19 7'],
  'check-circle': ['M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18z', 'M8 12l3 3 5-6'],
  alert: ['M12 4 2.7 20h18.6L12 4z', 'M12 9v5', 'M12 17h.01'],
  'x-circle': ['M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18z', 'M9 9l6 6', 'M15 9l-6 6'],
  clock: ['M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18z', 'M12 7v5l3 2'],
  loader: ['M12 3a9 9 0 0 1 9 9'],
  menu: ['M4 7h16', 'M4 12h16', 'M4 17h16'],
  close: ['M6 6l12 12', 'M18 6L6 18'],
  folder: [
    'M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V7z',
  ],
  database: [
    'M12 8c4.4 0 8-1.3 8-3s-3.6-3-8-3-8 1.3-8 3 3.6 3 8 3z',
    'M4 5v14c0 1.7 3.6 3 8 3s8-1.3 8-3V5',
    'M4 12c0 1.7 3.6 3 8 3s8-1.3 8-3',
  ],
  shield: ['M12 3l7 3v6c0 4.2-3 7-7 9-4-2-7-4.8-7-9V6z'],
  external: ['M14 4h6v6', 'M20 4l-9 9', 'M18 14v5a1 1 0 0 1-1 1H5a1 1 0 0 1-1-1V7a1 1 0 0 1 1-1h5'],
  server: ['M4 4h16v6H4z', 'M4 14h16v6H4z', 'M8 7h.01', 'M8 17h.01'],
  calendar: ['M5 5h14a1 1 0 0 1 1 1v14H4V6a1 1 0 0 1 1-1z', 'M8 3v4', 'M16 3v4', 'M4 10h16'],
  archive: ['M4 7h16v13H4z', 'M3 4h18v3H3z', 'M9 11h6'],
  download: ['M12 4v10', 'M8 10l4 4 4-4', 'M4 19h16'],
  upload: ['M12 20V10', 'M8 14l4-4 4 4', 'M4 5h16'],
  'arrow-left': ['M19 12H5', 'M11 6l-6 6 6 6'],
  sun: [
    'M12 16a4 4 0 1 0 0-8 4 4 0 0 0 0 8z',
    'M12 2v2',
    'M12 20v2',
    'M4.2 4.2l1.4 1.4',
    'M18.4 18.4l1.4 1.4',
    'M2 12h2',
    'M20 12h2',
    'M4.2 19.8l1.4-1.4',
    'M18.4 5.6l1.4-1.4',
  ],
  moon: ['M21 12.8A9 9 0 1 1 11.2 3a7 7 0 0 0 9.8 9.8z'],
  bell: ['M6 8a6 6 0 0 1 12 0c0 7 3 9 3 9H3s3-2 3-9', 'M10.3 21a1.94 1.94 0 0 0 3.4 0'],
  pulse: ['M3 12h4l3-8 4 16 3-8h4'],
  file: ['M6 3h9l3 3v15H6z', 'M9 9h3', 'M9 13h6', 'M9 17h4'],
}
