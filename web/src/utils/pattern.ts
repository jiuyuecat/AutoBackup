/**
 * 过滤器正则是 Go RE2 语法，服务端用 regexp.Compile 校验。
 * 浏览器只有 ECMAScript 正则，直接 new RegExp 会把合法的 Go 写法
 * （最常见的是 (?i) 内联标志）误判为错误。这里在“仅做客户端基础检查”
 * 的前提下，把少量 Go 写法转换成 JS 可编译的等价形式；原字符串始终
 * 原样提交，服务端仍是最终权威。
 */
export function patternError(pattern: string): string | null {
  const trimmed = pattern.trim()
  if (trimmed === '') return '规则不能为空'

  let source = trimmed
  // 去掉全局内联标志 (?i)/(?m)/(?s)/(?U) 及组合；作用域写法转成非捕获组。
  let previous = ''
  while (previous !== source) {
    previous = source
    source = source
      .replace(/\(\?[imsU]+\)/g, '')
      .replace(/\(\?[imsU]+:/g, '(?:')
  }
  // Go 的命名捕获组写法 (?P<name>...) 在 JS 中对应 (?<name>...)。
  source = source.replace(/\(\?P<([A-Za-z_][A-Za-z0-9_]*)>/g, '(?<$1>')

  try {
    new RegExp(source)
    return null
  } catch {
    return '正则表达式语法无效'
  }
}
