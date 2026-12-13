// dev/mock-api.ts 以 Node 配置（无 DOM lib）导入本模块，而 i18n 使用 window/document；
// 显式引用 DOM lib，保证 tsconfig.node.json 的类型检查能通过。
/// <reference lib="dom" />
import { t } from '../i18n'

/**
 * 过滤器正则由服务端按 Go RE2 语法编译校验。
 * 浏览器只有 ECMAScript 正则，既会误报 (?i) 等合法 Go 写法，也会放过 RE2
 * 不支持的写法，因此这里不再用 new RegExp 做语法权威判断。
 * 仅做非空等基础检查，最终以服务端校验为准；原字符串始终原样提交。
 */
export function patternError(pattern: string): string | null {
  return pattern.trim() === '' ? t('misc.patternRequired') : null
}
