package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"chatgptapi/internal/admin"
	"chatgptapi/internal/logging"
	"chatgptapi/internal/modelapi"
)

type modelConfig struct {
	Models []string `json:"models"`
}

func main() {
	if err := run(); err != nil {
		logging.Errorf("启动失败：%v", err)
		os.Exit(1)
	}
}

func run() error {
	apiKey := strings.TrimSpace(os.Getenv("CHATGPT2API_GO_API_KEY"))
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("CHATGPT2API_AUTH_KEY"))
	}
	if apiKey == "" {
		return errors.New("未设置 CHATGPT2API_GO_API_KEY 或 CHATGPT2API_AUTH_KEY")
	}
	configPath := strings.TrimSpace(os.Getenv("CHATGPT2API_GO_MODELS_FILE"))
	if configPath == "" {
		configPath = "models.json"
	}
	configBytes, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("读取模型配置 %q 失败：%w", configPath, err)
	}
	var config modelConfig
	if err := json.Unmarshal(configBytes, &config); err != nil {
		return fmt.Errorf("解析模型配置 %q 失败：%w", configPath, err)
	}
	if len(config.Models) == 0 {
		return errors.New("模型配置 models 不能为空")
	}
	for index, model := range config.Models {
		if strings.TrimSpace(model) == "" {
			return fmt.Errorf("模型配置 models[%d] 不能为空", index)
		}
	}

	dataDirectory := strings.TrimSpace(os.Getenv("CHATGPT2API_GO_DATA_DIR"))
	if dataDirectory == "" {
		dataDirectory = "data"
	}
	if err := os.MkdirAll(dataDirectory, 0o700); err != nil {
		return fmt.Errorf("创建 Go 独立数据目录失败：%w", err)
	}
	store, err := admin.Open(dataDirectory + string(os.PathSeparator) + "go-admin.db")
	if err != nil {
		return err
	}
	defer store.Close()
	logging.SetLevelsProvider(func() []string {
		settings := store.PublicSettings()
		levels, _ := settings["log_levels"].([]any)
		result := make([]string, 0, len(levels))
		for _, level := range levels {
			result = append(result, fmt.Sprint(level))
		}
		return result
	})
	if err := store.RecoverEditableTasks(); err != nil {
		return fmt.Errorf("恢复可编辑文件任务失败：%w", err)
	}
	if err := store.RecoverQuotaReservations(); err != nil {
		return fmt.Errorf("恢复额度预留失败：%w", err)
	}
	models := store.APIModels()
	if len(models) == 0 {
		models = config.Models
		if err := store.SaveModels(models); err != nil {
			return fmt.Errorf("初始化模型设置失败：%w", err)
		}
	}

	address := strings.TrimSpace(os.Getenv("CHATGPT2API_GO_ADDR"))
	if address == "" {
		address = "127.0.0.1:13001"
	}
	modelHandler, err := modelapi.New(apiKey, models)
	if err != nil {
		return fmt.Errorf("初始化模型 API 失败：%w", err)
	}
	defer func() {
		shutdownContext, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelShutdown()
		if err := modelHandler.Shutdown(shutdownContext); err != nil {
			logging.Errorf("停止可编辑文件任务失败：%v", err)
		}
	}()
	modelHandler.SetKeyValidator(store.ValidateUserKey)
	modelHandler.SetStore(store)
	requestLimiter := admin.NewRequestLimiter(store)
	modelHandler.SetRequestLimiter(requestLimiter)
	adminHandler := admin.NewHandler(store, apiKey, modelHandler.ReplaceModels)
	adminHandler.SetRequestLimiter(requestLimiter)
	defer func() {
		shutdownContext, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelShutdown()
		if err := adminHandler.Shutdown(shutdownContext); err != nil {
			logging.Errorf("停止图片任务 worker 失败：%v", err)
		}
	}()
	backgroundContext, cancelBackground := context.WithCancel(context.Background())
	defer cancelBackground()
	if err := adminHandler.StartBackground(backgroundContext); err != nil {
		return fmt.Errorf("启动后台任务失败：%w", err)
	}
	mux := http.NewServeMux()
	mux.Handle("/v1/", modelHandler)
	mux.Handle("/files/", modelHandler)
	mux.Handle("/healthz", modelHandler)
	mux.Handle("/", adminHandler)

	requestTimeout := 600
	if raw, ok := store.PublicSettings()["console_request_timeout_secs"].(float64); ok && raw >= 30 {
		requestTimeout = int(raw)
	}
	server := &http.Server{
		Addr:              address,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       0,
		WriteTimeout:      time.Duration(requestTimeout) * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	logging.Infof("Go 原型服务监听于 http://%s", address)
	signalContext, stopSignal := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignal()
	go func() {
		<-signalContext.Done()
		shutdownContext, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelShutdown()
		_ = server.Shutdown(shutdownContext)
	}()
	err = server.ListenAndServe()
	cancelBackground()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
