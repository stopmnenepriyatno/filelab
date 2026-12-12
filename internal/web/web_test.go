package web

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestPageLogicSmoke выполняет настоящий app.js на фейковом DOM
// (testdata/check.mjs) и проверяет, что строки таблицы, панель
// подробности и блок ошибки отрисованы верно. Он существует потому, что
// Go-тесты никогда не касаются логики страницы, а однажды молчаливый сбой
// отрисовки сделал список задач невидимым в браузере, когда все Go-тесты
// оставались зелёными. Пропускается там, где нет node (например, на VPS),
// — проверка является страховкой на стороне разработчика.
func TestPageLogicSmoke(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping page-logic smoke")
	}
	script, err := filepath.Abs(filepath.Join("testdata", "check.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, script).CombinedOutput()
	t.Log(string(out))
	if err != nil {
		t.Fatalf("page logic smoke failed: %v", err)
	}
}
