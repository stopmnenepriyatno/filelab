// Пакет web встраивает одностраничный браузерный интерфейс (чистые
// HTML/CSS/JS, без фреймворка и сборки) и раздаёт его через
// http.FileServer поверх встраиваемой FS: развёрнутый бинарник возит
// собственный интерфейс, а страница общается только с JSON API.
package web

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed index.html style.css app.js
var assets embed.FS

// Handler отдаёт index.html (на /), style.css и app.js.
// Неизвестные пути отвечают 404 без листинга каталога: fs.FS по самой
// своей конструкции запрещает выход за его пределы.
//
// Проверка кэша принудительная: ресурсы лежат внутри бинарника, поэтому
// перезапуск развёртывания должен проявляться без двойного нажатия
// перезагрузки браузером.
func Handler() http.Handler {
	sub, err := fs.Sub(assets, ".")
	if err != nil { // пути embed — константы времени компиляции
		panic("web: embedded assets missing: " + err.Error())
	}
	files := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
}
