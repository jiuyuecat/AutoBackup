// Package webassets 以只读文件系统形式暴露已构建的前端资源。
//
// go:embed 只能引用包目录内的文件，因此前端产物放在 web/dist，再由 Dist
// 返回以 dist 为根的子文件系统，供 internal/web 直接服务。这样 P0 的占位
// 前端和 P1 之后的构建产物都能被编译进单个可执行文件。
package webassets

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var distFS embed.FS

// Dist 返回 web/dist 的内容，index.html 位于根目录。
func Dist() fs.FS {
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		// dist 由 go:embed 保证存在，走到这里说明构建布局被破坏。
		panic("webassets: 无法定位 dist 资源: " + err.Error())
	}
	return sub
}
