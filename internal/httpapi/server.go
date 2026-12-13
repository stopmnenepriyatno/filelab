// Пакет httpapi открывает браузеру очередь задач: загрузки становятся
// задачами в очереди, а всё долгое оставляет себе процесс worker.
//
// Обработчики здесь намеренно не обрабатывают аудио: загруженному WAV
// делается дешёвая проверка заголовка (достаточно, чтобы отвергнуть явный
// мусор с внятным сообщением), а полная проверка позже — в дочернем
// процессе задания. Запрос, прошедший проверку, всё ещё может позже упасть
// как failed-задача: авторитет — очередь, а не HTTP-слой.
//
// Политика загрузки взята из методички курсовой: форма multipart с
// повторяющимся полем «files» (1..10 файлов, не больше 10 МиБ на файл и
// 50 МиБ на запрос) и строковым полем «params» с JSON-параметрами темы.
// Сверху к этим общим правилам стоят ограничения темы 11: 2..5 WAV-файлов
// и ровно один JSON смещений. Сырое тело ограничено 64 МиБ, чтобы
// служебные байты multipart не прятали бесконечный поток. Загруженные
// байты пишутся по сгенерированным именам внутри корня загрузок — имя
// файла пользователя показывается обратно, но никогда не используется
// как путь.
package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"filelab/internal/storage"
	"filelab/internal/web"
)

// Лимиты одного запроса загрузки (см. комментарий пакета).
const (
	// MaxFileBytes — потолок одного файла формы «files»: методичка даёт
	// 10 МиБ на файл, и WAV, и JSON смещений подпадают под него.
	MaxFileBytes        = int64(10 << 20)
	MaxTotalUploadBytes = int64(50 << 20) // все файлы одного запроса
	MaxRequestBodyBytes = int64(64 << 20) // потолок HTTP-тела с надбавкой multipart
	MaxFormFiles        = 10              // файлов в одном запросе, по методичке
	MaxParamsBytes      = int64(64 << 10) // строковое поле «params»
	MinWAVFiles         = 2               // ограничения темы 11
	MaxWAVFiles         = 5
	// MaxOffsetsBytes повторяет лимит самого модуля audio, поэтому файл,
	// пропущенный HTTP-слоем, никогда не будет позже отвергнут по размеру.
	MaxOffsetsBytes  = int64(1 << 20)
	defaultListLimit = 100 // 100 свежих задач, как показывает страница
)

// jobIDPattern сторожит каждый id из URL: ids генерирует storage.CreateJob
// как 32 hex-символа; всё остальное не может быть нашим, и зондирование
// странными строками не должно доходить до базы данных.
var jobIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Server хранит зависимости HTTP-обработчиков. Хранилище разделяется с
// worker через файл SQLite; этот процесс ничего не захватывает.
type Server struct {
	store      *storage.Store
	uploadRoot string
	version    string
	topic      string
	log        *log.Logger
}

// Config настраивает New.
type Config struct {
	// Store обязателен; API без него не запускается.
	Store *storage.Store
	// UploadRoot — каталог, внутри которого складываются загрузки
	// (внутри создаются подкаталоги на задачу). Обязателен.
	UploadRoot string
	// Version передаётся в /api/health (информация о сборке, из ldflags).
	Version string
	// Log получает по строке на запрос и каждую внутреннюю ошибку.
	Log *log.Logger
}

// New проверяет конфигурацию и возвращает владельца обработчиков.
func New(cfg Config) (*Server, error) {
	if cfg.Store == nil {
		return nil, errors.New("httpapi: хранилище обязательно")
	}
	if cfg.UploadRoot == "" {
		return nil, errors.New("httpapi: каталог загрузок обязателен")
	}
	root, err := filepath.Abs(cfg.UploadRoot)
	if err != nil {
		return nil, fmt.Errorf("httpapi: каталог загрузок: %w", err)
	}
	if cfg.Log == nil {
		cfg.Log = log.New(os.Stderr, "api ", log.LstdFlags|log.Lmsgprefix)
	}
	if cfg.Version == "" {
		cfg.Version = "dev"
	}
	return &Server{
		store:      cfg.Store,
		uploadRoot: root,
		version:    cfg.Version,
		topic:      "11",
		log:        cfg.Log,
	}, nil
}

// Handler собирает таблицу маршрутов:
//
//	GET  /                                   веб-страница (встроена)
//	GET  /api/health                         живость, версия и тема
//	POST /api/jobs                           multipart-загрузка -> задача (202)
//	GET  /api/jobs                           100 свежих задач
//	GET  /api/jobs/{id}                      одна задача с её входами
//	GET  /api/jobs/{id}/results/{mix.wav|report.json}
//
// В ServeMux Go 1.19 нет шаблонов с методом, поэтому каждый обработчик
// сам проверяет свои методы и иначе отвечает 405 с заголовком Allow.
// Все ответы проходят через журнал доступа.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", web.Handler())
	mux.HandleFunc("/api/health", s.handleHealth)
	mux.HandleFunc("/api/jobs", s.handleJobsCollection)
	mux.HandleFunc("/api/jobs/", s.handleJobSubtree)
	return s.logRequests(mux)
}

// logRequests пишет по строке журнала доступа на запрос; в бою API
// работает под systemd/Caddy, но и простой дамп journald должен
// показывать, что просил браузер.
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.log.Printf("%s %s -> %d (%d bytes)", r.Method, r.URL.Path, rec.status, rec.written)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status  int
	written int64
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.written += int64(n)
	return n, err
}

// methodAllowed отвечает 405 (с Allow), если метод запроса не из
// перечисленных; возвращает признак, можно ли продолжать обработку.
func methodAllowed(w http.ResponseWriter, r *http.Request, methods ...string) bool {
	for _, m := range methods {
		if r.Method == m {
			return true
		}
	}
	if r.Method == http.MethodHead && contains(methods, http.MethodGet) {
		return true // неявный HEAD для GET допустим и для JSON, и для файлов
	}
	w.Header().Set("Allow", strings.Join(methods, ", "))
	writeError(w, http.StatusMethodNotAllowed, "метод не разрешён")
	return false
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// errorView — единая форма ошибки всех эндпоинтов; message всегда можно
// показать пользователю (внутренности ушли в журнал).
type errorView struct {
	Error string `json:"error"`
}

// writeError ничего не логирует: внутренние проблемы логируют вызывающие
// со своим контекстом, а пользовательские ошибки уже в сообщении.
func writeError(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(errorView{Error: message})
}

// writeJSON отдаёт v; сбой кодирования уже не может изменить код
// состояния, поэтому незавершённое тело просто бросается.
func writeJSON(w http.ResponseWriter, code int, v any) {
	// Статусы опрашивают каждые пару секунд; закэшированный снимок
	// показывал бы задачу queued долго после того, как worker ушёл вперёд.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		// Строка состояния уже ушла клиенту; битый пайп здесь — это уход
		// клиента, и сообщить уже нечего.
		_ = err
	}
}

// internalError логирует неожиданное падение и отвечает чистое 500,
// чтобы внутренние пути и тексты ошибок никогда не утекали в браузер.
func (s *Server) internalError(w http.ResponseWriter, r *http.Request, action string, err error) {
	s.log.Printf("%s %s: %s: %v", r.Method, r.URL.Path, action, err)
	writeError(w, http.StatusInternalServerError, "внутренняя ошибка")
}
