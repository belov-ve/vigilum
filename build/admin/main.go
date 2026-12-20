package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata"

	"gopkg.in/yaml.v3"
	"vigilum/version"
)

// Вшиваем HTML-код фронтенда прямо в бинарник с помощью директивы go:embed.
// Это делает утилиту полностью автономной и переносимой.
//
//go:embed index.html
var indexHTML []byte

// Структура конфигурации шаблонов уведомлений (совпадает с основным приложением).
type TemplatesConfig struct {
	Down     string `yaml:"down" json:"down"`
	Up       string `yaml:"up" json:"up"`
	Enabled  string `yaml:"enabled" json:"enabled"`
	Disabled string `yaml:"disabled" json:"disabled"`
}

// Структура конфигурации отдельного сервиса.
type ServiceConfig struct {
	ID            string `yaml:"id" json:"id"`
	Name          string `yaml:"name" json:"name"`
	Type          string `yaml:"type" json:"type"`
	Target        string `yaml:"target" json:"target"`
	Enabled       bool   `yaml:"enabled" json:"enabled"`
	Retries       *int   `yaml:"retries,omitempty" json:"retries"`
	RetryInterval string `yaml:"retry_interval,omitempty" json:"retry_interval,omitempty"`
	GroupID       string `yaml:"group_id,omitempty" json:"group_id,omitempty"` // Необязательная принадлежность к одной группе.
}

// GroupConfig описывает папку сервисов с постоянным идентификатором.
type GroupConfig struct {
	ID   string `yaml:"id" json:"id"`
	Name string `yaml:"name" json:"name"`
}

// Глобальная структура YAML-файла конфигурации.
type Config struct {
	Templates            TemplatesConfig `yaml:"templates" json:"templates"`
	Groups               []GroupConfig   `yaml:"groups,omitempty" json:"groups"`
	Services             []ServiceConfig `yaml:"services" json:"services"`
	DefaultRetries       int             `yaml:"-" json:"default_retries"`        // Значение по умолчанию для количества попыток
	DefaultRetryInterval string          `yaml:"-" json:"default_retry_interval"` // Значение по умолчанию для паузы перепроверки
}

// Структура для быстрого включения/отключения сервиса через API.
type ToggleRequest struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
}

const sessionDuration = 12 * time.Hour

var (
	// Мьютекс для предотвращения состояния гонки при одновременном чтении/записи config.yaml.
	configMu sync.Mutex
	// Путь к файлу конфигурации, считываемый при запуске.
	configPath string
	// Учетные данные администратора для авторизации.
	adminUser string
	adminPass string

	// Хранилище активных сессий (токен -> время истечения)
	sessions   = make(map[string]time.Time)
	sessionsMu sync.Mutex

	// URL-адрес API демона Vigilum для получения текущих статусов здоровья.
	vigilumAPIURL string

	// Значения по умолчанию для количества попыток и паузы, считываемые при запуске.
	defaultRetries       int
	defaultRetryInterval string

	// Кэшированные значения по умолчанию, запрашиваемые от демона Vigilum
	cachedDefaultRetries       int
	cachedDefaultRetryInterval string
	defaultsFetched            bool
	defaultsMu                 sync.Mutex
)

func main() {
	// Инициализируем глобальный логгер с учетом уровня логирования из переменной окружения LOG_LEVEL.
	initLogger()

	slog.Info("Запуск административной панели vigilum-admin v" + version.Version())

	// Получаем порт для HTTP-сервера.
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	// Получаем путь к конфигурационному файлу.
	configPath = os.Getenv("CONFIG_PATH")
	if configPath == "" {
		configPath = "config.yaml"
	}

	// Считываем адрес API демона Vigilum.
	vigilumAPIURL = os.Getenv("VIGILUM_API_URL")
	if vigilumAPIURL == "" {
		vigilumAPIURL = "http://vigilum:8080"
	}

	// Считываем значения по умолчанию для отображения в плейсхолдерах веб-интерфейса.
	defaultRetries = 3
	if defaultRetriesStr := os.Getenv("DEFAULT_RETRIES"); defaultRetriesStr != "" {
		fmt.Sscanf(defaultRetriesStr, "%d", &defaultRetries)
	}

	defaultRetryInterval = os.Getenv("DEFAULT_RETRY_INTERVAL")
	if defaultRetryInterval == "" {
		defaultRetryInterval = "2s"
	}

	// Логируем загруженные значения для отладки
	slog.Info("Загружены параметры по умолчанию для плейсхолдеров", "default_retries", defaultRetries, "default_retry_interval", defaultRetryInterval)

	// Считываем логин и пароль администратора.
	adminUser = os.Getenv("ADMIN_USERNAME")
	adminPass = os.Getenv("ADMIN_PASSWORD")

	if strings.TrimSpace(adminUser) == "" || strings.TrimSpace(adminPass) == "" {
		slog.Error("Задайте непустые ADMIN_USERNAME и ADMIN_PASSWORD")
		os.Exit(1)
	}

	// Создаем роутер.
	mux := http.NewServeMux()

	// Главная страница — отдает встроенный HTML.
	mux.HandleFunc("GET /", handleIndex)
	// Проверка доступности HTTP-сервера панели для Docker и внешнего мониторинга.
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "healthy", "time": time.Now().Format(time.RFC3339)})
	})

	// Авторизация и выход.
	mux.HandleFunc("POST /api/auth/login", handleLogin)
	mux.HandleFunc("POST /api/auth/logout", handleLogout)

	// REST API эндпоинты.
	mux.HandleFunc("GET /api/config", handleGetConfig)
	mux.HandleFunc("POST /api/config", handleSaveConfig)
	mux.HandleFunc("POST /api/services/toggle", handleToggleService)
	mux.HandleFunc("GET /api/statuses", handleGetStatuses)
	// Бэкап и восстановление конфигурации.
	mux.HandleFunc("GET /api/config/export", handleExportConfig)
	mux.HandleFunc("POST /api/config/import", handleImportConfig)

	// Оборачиваем роутер в Middleware для авторизации по сессионным Cookies.
	handlerWithAuth := sessionAuthMiddleware(mux)

	// Настройка HTTP-сервера.
	server := &http.Server{
		Addr:         ":" + port,
		Handler:      handlerWithAuth,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}

	// Канал для отслеживания сигналов завершения процесса (graceful shutdown).
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	// Создаем главный контекст приложения для фоновых задач.
	appCtx, appCancel := context.WithCancel(context.Background())
	defer appCancel()

	// Запускаем фоновую асинхронную горутину для неблокирующего получения параметров по умолчанию от демона Vigilum.
	go fetchDefaultsAsync(appCtx)

	go func() {
		slog.Info("Панель управления запущена", "address", "http://localhost:"+port, "config", configPath)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("Критическая ошибка HTTP-сервера", "error", err)
			os.Exit(1)
		}
	}()

	// Ожидаем сигнал прерывания.
	<-stop
	slog.Info("Завершение работы vigilum-admin...")

	// Даем серверу 5 секунд на завершение активных запросов.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := server.Shutdown(ctx); err != nil {
		slog.Error("Ошибка при graceful shutdown сервера", "error", err)
	}

	slog.Info("Панель управления успешно остановлена")
}

// Структура для параметров входа
type LoginCredentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// Генерация случайного безопасного сессионного токена
func generateSessionToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// Резервный вариант на случай непредвиденных ошибок с энтропией
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// POST /api/auth/login: Проверяет учетные данные и устанавливает сессионную куку.
func handleLogin(w http.ResponseWriter, r *http.Request) {
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Failed to read request body", http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	var creds LoginCredentials
	if err := json.Unmarshal(bodyBytes, &creds); err != nil {
		http.Error(w, "Invalid JSON format", http.StatusBadRequest)
		return
	}

	// Отладочное логирование попытки входа
	slog.Debug("Попытка авторизации пользователя", "username", creds.Username)

	// Сравнение учетных данных с защитой от атак по времени (Timing Attacks)
	if subtle.ConstantTimeCompare([]byte(creds.Username), []byte(adminUser)) != 1 ||
		subtle.ConstantTimeCompare([]byte(creds.Password), []byte(adminPass)) != 1 {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"Неверное имя пользователя или пароль"}`))
		return
	}

	// Создаем сессионный токен
	token := generateSessionToken()

	sessionsMu.Lock()
	sessions[token] = time.Now().Add(sessionDuration)
	sessionsMu.Unlock()

	// Отладочное логирование успешного создания сессии
	slog.Debug("Создана новая сессия администратора", "username", creds.Username, "token", token)

	// Устанавливаем HTTP-only куку
	http.SetCookie(w, &http.Cookie{
		Name:     "session_token",
		Value:    token,
		Path:     "/",
		Expires:  time.Now().Add(sessionDuration),
		HttpOnly: true,
		Secure:   false, // false для возможности локального тестирования по HTTP
		SameSite: http.SameSiteStrictMode,
	})

	slog.Info("Администратор успешно вошел в систему", "username", creds.Username)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

// POST /api/auth/logout: Сбрасывает текущую сессию и удаляет куку.
func handleLogout(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie("session_token")
	if err == nil {
		sessionsMu.Lock()
		delete(sessions, cookie.Value)
		sessionsMu.Unlock()
		// Отладочное логирование удаления сессии
		slog.Debug("Удалена сессия администратора по токену", "token", cookie.Value)
	}

	// Удаляем куку на клиенте (сдвигая время назад)
	http.SetCookie(w, &http.Cookie{
		Name:     "session_token",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   false,
		SameSite: http.SameSiteStrictMode,
	})

	slog.Info("Администратор вышел из системы")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

// Middleware для авторизации на основе сессионных Cookies.
func sessionAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Разрешаем свободный доступ к главной странице, проверке здоровья, авторизации и сбросу сессии.
		if r.URL.Path == "/" || r.URL.Path == "/health" || r.URL.Path == "/api/auth/login" || r.URL.Path == "/api/auth/logout" {
			// Отладочное логирование доступа к публичным путям
			slog.Debug("Доступ разрешен к публичному эндпоинту", "path", r.URL.Path)
			next.ServeHTTP(w, r)
			return
		}

		// Для остальных эндпоинтов проверяем куку сессии
		cookie, err := r.Cookie("session_token")
		if err != nil {
			// Отладочное логирование отсутствия куки сессии
			slog.Debug("Запрос к защищенному эндпоинту отклонен: отсутствует кука сессии", "path", r.URL.Path)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("401 Unauthorized\n"))
			return
		}

		token := cookie.Value
		sessionsMu.Lock()
		expireTime, exists := sessions[token]
		if !exists || time.Now().After(expireTime) {
			if exists {
				delete(sessions, token)
			}
			sessionsMu.Unlock()

			// Отладочное логирование невалидности/истечения сессии
			slog.Debug("Запрос к защищенному эндпоинту отклонен: сессия не существует или истекла", "path", r.URL.Path, "token", token)

			// Сбрасываем невалидную куку
			http.SetCookie(w, &http.Cookie{
				Name:     "session_token",
				Value:    "",
				Path:     "/",
				MaxAge:   -1,
				HttpOnly: true,
				Secure:   false,
				SameSite: http.SameSiteStrictMode,
			})

			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("401 Unauthorized\n"))
			return
		}

		// Продлеваем сессию при активности (sliding window)
		sessions[token] = time.Now().Add(sessionDuration)
		sessionsMu.Unlock()

		// Отладочное логирование успешной авторизации защищенного запроса
		slog.Debug("Авторизация пройдена, сессия продлена", "path", r.URL.Path, "token", token)

		next.ServeHTTP(w, r)
	})
}

// Отдает встроенный index.html с запретом кэширования, чтобы изменения версий вступали в силу сразу.
func handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
	w.WriteHeader(http.StatusOK)
	// Подставляем версию из общего файла в безопасное текстовое содержимое страницы.
	_, _ = w.Write([]byte(strings.ReplaceAll(string(indexHTML), "{{VIGILUM_VERSION}}", html.EscapeString(version.Version()))))
}

// GET /api/config: Читает config.yaml и отдает его в JSON-формате.
func handleGetConfig(w http.ResponseWriter, r *http.Request) {
	// Отладочное логирование запроса конфигурации
	slog.Debug("Получен запрос на чтение файла конфигурации")
	configMu.Lock()
	defer configMu.Unlock()

	cfg, revision, err := readConfigFile()
	if err != nil {
		slog.Error("Не удалось прочитать файл конфигурации", "path", configPath, "error", err)
		http.Error(w, "Failed to read configuration file: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("X-Config-Revision", revision)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(cfg)
}

// POST /api/config: Принимает обновленный JSON, валидирует и записывает в config.yaml.
func handleSaveConfig(w http.ResponseWriter, r *http.Request) {
	// Отладочное логирование начала процесса сохранения
	slog.Debug("Получен запрос на сохранение новой конфигурации")
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Failed to read request body", http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	var newCfg Config
	if err := json.Unmarshal(bodyBytes, &newCfg); err != nil {
		http.Error(w, "Invalid JSON format: "+err.Error(), http.StatusBadRequest)
		return
	}

	// Валидация конфигурации.
	if err := validateConfig(newCfg); err != nil {
		slog.Warn("Ошибка валидации конфигурации при сохранении", "error", err)
		http.Error(w, "Validation error: "+err.Error(), http.StatusBadRequest)
		return
	}

	configMu.Lock()
	defer configMu.Unlock()

	if !checkConfigRevision(w, r) {
		return
	}

	// Записываем обновленные данные в файл.
	if err := writeConfigFile(newCfg); err != nil {
		slog.Error("Не удалось записать конфигурацию в файл", "path", configPath, "error", err)
		http.Error(w, "Failed to write configuration: "+err.Error(), http.StatusInternalServerError)
		return
	}

	slog.Info("Конфигурация успешно обновлена администратором")
	// Возвращаем редакцию сохранённого файла.
	setConfigRevisionHeader(w)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"saved"}`))
}

// POST /api/services/toggle: Быстро переключает флаг enabled у сервиса по его ID.
func handleToggleService(w http.ResponseWriter, r *http.Request) {
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Failed to read body", http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	var req ToggleRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	// Отладочное логирование запроса на переключение статуса сервиса
	slog.Debug("Получен запрос на переключение статуса активности сервиса", "id", req.ID, "enabled", req.Enabled)

	if req.ID == "" {
		http.Error(w, "Service ID is required", http.StatusBadRequest)
		return
	}

	configMu.Lock()
	defer configMu.Unlock()

	// Читаем текущий файл.
	cfg, revision, err := readConfigFile()
	if err != nil {
		http.Error(w, "Failed to read configuration: "+err.Error(), http.StatusInternalServerError)
		return
	}

	if !matchConfigRevision(w, r, revision) {
		return
	}
	// Ищем сервис по ID и меняем его флаг enabled.
	found := false
	for i := range cfg.Services {
		if cfg.Services[i].ID == req.ID {
			cfg.Services[i].Enabled = req.Enabled
			found = true
			break
		}
	}

	if !found {
		http.Error(w, "Service not found", http.StatusNotFound)
		return
	}

	// Перезаписываем файл.
	if err := writeConfigFile(*cfg); err != nil {
		http.Error(w, "Failed to write configuration: "+err.Error(), http.StatusInternalServerError)
		return
	}

	slog.Info("Статус мониторинга сервиса изменен", "id", req.ID, "enabled", req.Enabled)
	// Возвращаем редакцию сохранённого файла.
	setConfigRevisionHeader(w)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

// GET /api/config/export: Отдает рав файл config.yaml для скачивания на компьютер администратора.
func handleExportConfig(w http.ResponseWriter, r *http.Request) {
	// Отладочное логирование экспорта конфигурации
	slog.Debug("Получен запрос на экспорт файла конфигурации")
	configMu.Lock()
	defer configMu.Unlock()

	// Читаем файл как есть, чтобы сохранить оригинальное форматирование YAML.
	fileBytes, err := os.ReadFile(configPath)
	if err != nil {
		slog.Error("Не удалось прочитать конфигурацию для экспорта", "error", err)
		http.Error(w, "Failed to read configuration: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// Заголовки для скачивания: генерируем динамическое имя файла вида config-vigilum-YYYYMMDD-HHMM.yaml
	filename := fmt.Sprintf("config-vigilum-%s.yaml", time.Now().Format("20060102-1504"))
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(fileBytes)
}

// POST /api/config/import: Принимает загруженный YAML-файл, валидирует и применяет его как новую конфигурацию.
func handleImportConfig(w http.ResponseWriter, r *http.Request) {
	// Отладочное логирование импорта конфигурации
	slog.Debug("Получен запрос на импорт файла конфигурации")
	// Ограничиваем размер загрузки до 1 МБ для защиты от злоупотребления.
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)

	if err := r.ParseMultipartForm(1 << 20); err != nil {
		http.Error(w, "Failed to parse upload: "+err.Error(), http.StatusBadRequest)
		return
	}

	// Получаем файл из поля формы "config".
	file, _, err := r.FormFile("config")
	if err != nil {
		http.Error(w, "No file provided (expected field name: 'config'): "+err.Error(), http.StatusBadRequest)
		return
	}
	defer file.Close()

	fileBytes, err := io.ReadAll(file)
	if err != nil {
		http.Error(w, "Failed to read uploaded file: "+err.Error(), http.StatusBadRequest)
		return
	}

	// Парсим YAML-структуру.
	var cfg Config
	if err := yaml.Unmarshal(fileBytes, &cfg); err != nil {
		http.Error(w, "Invalid YAML format: "+err.Error(), http.StatusBadRequest)
		return
	}

	// Валидируем структуру конфигурации.
	if err := validateConfig(cfg); err != nil {
		slog.Warn("Ошибка валидации при импорте конфигурации", "error", err)
		http.Error(w, "Validation error: "+err.Error(), http.StatusBadRequest)
		return
	}

	configMu.Lock()
	defer configMu.Unlock()

	if !checkConfigRevision(w, r) {
		return
	}

	// Записываем валидированную конфигурацию на диск.
	if err := writeConfigFile(cfg); err != nil {
		slog.Error("Не удалось записать импортируемую конфигурацию", "error", err)
		http.Error(w, "Failed to write configuration: "+err.Error(), http.StatusInternalServerError)
		return
	}

	slog.Info("Конфигурация успешно импортирована из файла администратором")
	// Возвращаем редакцию сохранённого файла.
	setConfigRevisionHeader(w)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"imported"}`))
}

// Асинхронная фоновая горутина для периодического получения параметров по умолчанию от демона Vigilum.
// Не блокирует HTTP-обработчики и чтение конфигураций.
func fetchDefaultsAsync(ctx context.Context) {
	client := http.Client{
		Timeout: 500 * time.Millisecond,
	}

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		defaultsMu.Lock()
		alreadyFetched := defaultsFetched
		defaultsMu.Unlock()

		// Пробуем запросить параметры от демона
		resp, err := client.Get(vigilumAPIURL + "/api/defaults")
		if err == nil {
			if resp.StatusCode == http.StatusOK {
				var defaults struct {
					DefaultRetries       int    `json:"default_retries"`
					DefaultRetryInterval string `json:"default_retry_interval"`
				}
				if json.NewDecoder(resp.Body).Decode(&defaults) == nil {
					defaultsMu.Lock()
					cachedDefaultRetries = defaults.DefaultRetries
					cachedDefaultRetryInterval = defaults.DefaultRetryInterval
					defaultsFetched = true
					defaultsMu.Unlock()

					if !alreadyFetched {
						slog.Info("Успешно получены и кэшированы параметры по умолчанию от демона Vigilum", "default_retries", defaults.DefaultRetries, "default_retry_interval", defaults.DefaultRetryInterval)
					}
				}
			}
			resp.Body.Close()
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Вспомогательная функция чтения файла конфигурации.
// Выполняет неблокирующее чтение из локального кэша и файла без внешних HTTP-запросов.
func readConfigFile() (*Config, string, error) {
	fileBytes, err := readConfigBytes()
	if err != nil {
		return nil, "", err
	}

	var cfg Config
	if err := yaml.Unmarshal(fileBytes, &cfg); err != nil {
		return nil, "", err
	}
	if cfg.Services == nil {
		cfg.Services = []ServiceConfig{}
	}

	// Определяем значения по умолчанию из локального кэша или переменных окружения
	retriesVal := defaultRetries
	retryIntervalVal := defaultRetryInterval

	defaultsMu.Lock()
	if defaultsFetched {
		retriesVal = cachedDefaultRetries
		retryIntervalVal = cachedDefaultRetryInterval
	}
	defaultsMu.Unlock()

	// Устанавливаем значения по умолчанию для фронтенда
	cfg.DefaultRetries = retriesVal
	cfg.DefaultRetryInterval = retryIntervalVal

	return &cfg, configRevision(fileBytes), nil
}

// Отсутствующий файл считается пустой конфигурацией.
func readConfigBytes() ([]byte, error) {
	data, err := os.ReadFile(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// Хеш содержимого различает и изменения, сделанные в одну секунду.
func configRevision(data []byte) string {
	return fmt.Sprintf("\"%x\"", sha256.Sum256(data))
}

// Проверяем редакцию под тем же мьютексом, который защищает запись.
func checkConfigRevision(w http.ResponseWriter, r *http.Request) bool {
	data, err := readConfigBytes()
	if err != nil {
		http.Error(w, "Failed to read configuration revision", http.StatusInternalServerError)
		return false
	}
	return matchConfigRevision(w, r, configRevision(data))
}

// Запрос на изменение должен ссылаться на редакцию открытого снимка.
func matchConfigRevision(w http.ResponseWriter, r *http.Request, revision string) bool {
	expected := r.Header.Get("If-Match")
	if expected == "" {
		http.Error(w, "Configuration revision is required. Reload the page.", http.StatusPreconditionRequired)
		return false
	}
	if expected != revision {
		http.Error(w, "Configuration changed. Reload it before saving again.", http.StatusPreconditionFailed)
		return false
	}
	return true
}

// Возвращаем редакцию конфигурации для отслеживания изменений в панели.
func setConfigRevisionHeader(w http.ResponseWriter) {
	if data, err := readConfigBytes(); err == nil {
		w.Header().Set("X-Config-Revision", configRevision(data))
	}
}

// Вспомогательная функция записи файла конфигурации.
func writeConfigFile(cfg Config) error {
	yamlBytes, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}

	// Готовим файл рядом с оригиналом, чтобы замена выполнялась атомарно.
	mode := os.FileMode(0600)
	if info, err := os.Stat(configPath); err == nil {
		mode = info.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(configPath), ".config-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if err := tmp.Chmod(mode); err != nil {
		return err
	}
	if _, err := tmp.Write(yamlBytes); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), configPath); err != nil {
		// Docker запрещает заменять точку монтирования отдельного файла.
		// В этом случае обновляем содержимое того же файла, видимого обоим контейнерам.
		if errors.Is(err, syscall.EBUSY) {
			return os.WriteFile(configPath, yamlBytes, mode)
		}
		return fmt.Errorf("atomic replace failed: %w", err)
	}
	return nil
}

// Валидирует параметры конфигурации на корректность.
func validateConfig(cfg Config) error {
	seenIDs := make(map[string]bool)
	// Ссылки сервисов проверяются по уникальным идентификаторам существующих групп.
	groups := make(map[string]bool)
	for _, group := range cfg.Groups {
		if group.ID == "" || group.Name == "" || groups[group.ID] {
			return fmt.Errorf("invalid or duplicate group: %q", group.ID)
		}
		groups[group.ID] = true
	}

	for _, svc := range cfg.Services {
		if svc.GroupID != "" && !groups[svc.GroupID] {
			return fmt.Errorf("service '%s' references unknown group '%s'", svc.ID, svc.GroupID)
		}
		if svc.ID == "" {
			return errors.New("each service must have an 'id'")
		}
		if seenIDs[svc.ID] {
			return fmt.Errorf("duplicate service 'id' found: %s", svc.ID)
		}
		seenIDs[svc.ID] = true

		if svc.Name == "" {
			return fmt.Errorf("service '%s' must have a 'name'", svc.ID)
		}

		if svc.Target == "" {
			return fmt.Errorf("service '%s' must have a 'target'", svc.ID)
		}

		// Валидируем тип.
		switch svc.Type {
		case "ping", "http", "https", "tcp", "udp":
			// Валидный тип.
		default:
			return fmt.Errorf("service '%s' has unsupported type '%s'", svc.ID, svc.Type)
		}

		// Для HTTP- и HTTPS-проверок проверяем корректность URL.
		if svc.Type == "http" || svc.Type == "https" {
			if _, err := url.ParseRequestURI(svc.Target); err != nil {
				return fmt.Errorf("target for '%s' must be a valid URL: %w", svc.ID, err)
			}
		}

		// Повторы и пауза не могут быть отрицательными.
		if svc.Retries != nil && *svc.Retries < 0 {
			return fmt.Errorf("service '%s' retries must be non-negative", svc.ID)
		}
		// Проверяем формат retry_interval, если задан.
		if svc.RetryInterval != "" {
			duration, err := time.ParseDuration(svc.RetryInterval)
			if err != nil {
				return fmt.Errorf("service '%s' has invalid retry_interval format: %w", svc.ID, err)
			}
			if duration < 0 {
				return fmt.Errorf("service '%s' retry_interval must be non-negative", svc.ID)
			}
		}
	}

	return nil
}

// GET /api/statuses: Запрашивает текущие статусы у демона Vigilum и проксирует их клиенту.
func handleGetStatuses(w http.ResponseWriter, r *http.Request) {
	setConfigRevisionHeader(w)
	// Отладочное логирование запроса статусов
	slog.Debug("Получен запрос статусов сервисов, проксирование к демону Vigilum", "url", vigilumAPIURL)
	client := http.Client{
		Timeout: 1 * time.Second, // Ограничение таймаута 1 сек для предотвращения зависания панели при сбоях
	}

	resp, err := client.Get(vigilumAPIURL + "/api/statuses")
	if err != nil {
		slog.Warn("Не удалось связаться с демоном Vigilum для получения статусов", "url", vigilumAPIURL, "error", err)
		// Возвращаем пустой объект, чтобы фронтенд перешел в режим ожидания (Unknown / Checking)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		slog.Warn("Демон Vigilum вернул некорректный статус-код", "code", resp.StatusCode)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	// Отладочное логирование успешного проксирования статусов
	slog.Debug("Статусы успешно получены от демона и проксированы клиенту")
	_, _ = io.Copy(w, resp.Body)
}

// Инициализирует глобальный логгер slog в зависимости от переменной окружения LOG_LEVEL.
// По умолчанию используется уровень логирования INFO для обеспечения сбалансированного вывода.
func initLogger() {
	logLevelStr := os.Getenv("LOG_LEVEL")
	var level slog.Level

	// Определяем уровень логирования на основе полученного из окружения значения
	switch logLevelStr {
	case "DEBUG":
		level = slog.LevelDebug
	case "WARN", "WARNING":
		level = slog.LevelWarn
	case "ERROR":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}

	opts := &slog.HandlerOptions{
		Level: level,
	}
	// Создаем текстовый обработчик логов с выводом в стандартный поток вывода
	handler := slog.NewTextHandler(os.Stdout, opts)
	slog.SetDefault(slog.New(handler))
}
