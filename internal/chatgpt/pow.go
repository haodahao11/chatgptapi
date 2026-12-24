package chatgpt

import (
	"bytes"
	"crypto/rand"
	"crypto/sha3"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	rand2 "math/rand"
	"regexp"
	"strings"
	"time"
)

const DefaultPowScript = "https://chatgpt.com/backend-api/sentinel/sdk.js"

var (
	powCores          = []int{8, 16, 24, 32}
	powDocumentKeys   = []string{"__reactContainer$fzelfjyxej8", "_reactListening5dehydibo78", "location"}
	powScreenRes      = [][2]int{{1920, 1080}, {1440, 900}, {2560, 1440}, {3840, 2160}}
	powNavigatorKeys  = []string{"registerProtocolHandler−function registerProtocolHandler() { [native code] }", "storage−[object StorageManager]", "locks−[object LockManager]", "appCodeName−Mozilla", "permissions−[object Permissions]", "share−function share() { [native code] }", "webdriver−false", "managed−[object NavigatorManagedData]", "canShare−function canShare() { [native code] }", "vendor−Google Inc.", "mediaDevices−[object MediaDevices]", "vibrate−function vibrate() { [native code] }", "storageBuckets−[object StorageBucketManager]", "mediaCapabilities−[object MediaCapabilities]", "cookieEnabled−true", "virtualKeyboard−[object VirtualKeyboard]", "product−Gecko", "presentation−[object Presentation]", "onLine−true", "mimeTypes−[object MimeTypeArray]", "credentials−[object CredentialsContainer]", "serviceWorker−[object ServiceWorkerContainer]", "keyboard−[object Keyboard]", "gpu−[object GPU]", "doNotTrack", "serial−[object Serial]", "pdfViewerEnabled−true", "language−zh-CN", "geolocation−[object Geolocation]", "userAgentData−[object NavigatorUAData]", "getUserMedia−function getUserMedia() { [native code] }", "sendBeacon−function sendBeacon() { [native code] }", "hardwareConcurrency−32", "windowControlsOverlay−[object WindowControlsOverlay]"}
	powWindowKeys     = []string{"0", "window", "self", "document", "name", "location", "customElements", "history", "navigation", "innerWidth", "innerHeight", "scrollX", "scrollY", "visualViewport", "screenX", "screenY", "outerWidth", "outerHeight", "devicePixelRatio", "screen", "chrome", "navigator", "onresize", "performance", "crypto", "indexedDB", "sessionStorage", "localStorage", "scheduler", "alert", "atob", "btoa", "fetch", "matchMedia", "postMessage", "queueMicrotask", "requestAnimationFrame", "setInterval", "setTimeout", "caches", "__NEXT_DATA__", "__BUILD_MANIFEST", "__NEXT_PRELOADREADY"}
	scriptSrcPattern  = regexp.MustCompile(`<script[^>]+src="([^"]+)"`)
	dataBuildPattern  = regexp.MustCompile(`<html[^>]*data-build="([^"]*)"`)
	scriptDataBuildRe = regexp.MustCompile(`c/[^/]*/_`)
)

// ParsePowResources 从首页 HTML 提取脚本地址与 data-build。
func ParsePowResources(html string) ([]string, string) {
	sources := []string{}
	dataBuild := ""
	for _, match := range scriptSrcPattern.FindAllStringSubmatch(html, -1) {
		if len(match) > 1 && match[1] != "" {
			sources = append(sources, match[1])
			if dataBuild == "" {
				dataBuild = scriptDataBuildRe.FindString(match[1])
			}
		}
	}
	if len(sources) == 0 {
		sources = []string{DefaultPowScript}
	}
	if dataBuild == "" {
		if match := dataBuildPattern.FindStringSubmatch(html); len(match) > 1 {
			dataBuild = match[1]
		}
	}
	return sources, dataBuild
}

func legacyParseTime() string {
	zone := time.FixedZone("EST", -5*3600)
	return time.Now().In(zone).Format("Mon Jan 02 2006 15:04:05") + " GMT-0500 (Eastern Standard Time)"
}

func randomUUID() string {
	data := make([]byte, 16)
	_, _ = rand.Read(data)
	data[6] = (data[6] & 0x0f) | 0x40
	data[8] = (data[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", data[0:4], data[4:6], data[6:8], data[8:10], data[10:16])
}

func marshalNoEscape(value any) []byte {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	return bytes.TrimRight(buffer.Bytes(), "\n")
}

func buildPowConfig(userAgent string, scriptSources []string, dataBuild string) []any {
	randomNavigator := powNavigatorKeys[rand2.Intn(len(powNavigatorKeys))]
	randomWindow := powWindowKeys[rand2.Intn(len(powWindowKeys))]
	randomDocument := powDocumentKeys[rand2.Intn(len(powDocumentKeys))]
	scriptSource := DefaultPowScript
	if len(scriptSources) > 0 {
		scriptSource = scriptSources[rand2.Intn(len(scriptSources))]
	}
	screen := powScreenRes[rand2.Intn(len(powScreenRes))]
	perf := float64(time.Now().UnixNano()) / 1e6
	timeOffset := float64(time.Now().UnixNano())/1e6 - perf
	return []any{
		screen[0] + screen[1],
		legacyParseTime(),
		4294705152,
		1,
		userAgent,
		scriptSource,
		dataBuild,
		"en-US",
		"en-US,es-US,en,es",
		rand2.Float64(),
		randomNavigator,
		randomDocument,
		randomWindow,
		perf,
		randomUUID(),
		"",
		powCores[rand2.Intn(len(powCores))],
		timeOffset,
		0, 0, 0, 0, 0, 0, 0,
	}
}

// BuildLegacyRequirementsToken 生成 chat-requirements prepare 阶段使用的 p 参数。
func BuildLegacyRequirementsToken(userAgent string, scriptSources []string, dataBuild string) string {
	config := buildPowConfig(userAgent, scriptSources, dataBuild)
	return "gAAAAAC" + base64.StdEncoding.EncodeToString(marshalNoEscape(config))
}

func powGenerate(seed, difficulty string, config []any, limit int) (string, bool) {
	target, err := hex.DecodeString(difficulty)
	if err != nil || len(target) == 0 {
		return "", false
	}
	diffLen := len(difficulty) / 2
	seedBytes := []byte(seed)
	json1 := marshalNoEscape(config[:3])
	static1 := append(append([]byte{}, json1[:len(json1)-1]...), ',')
	json2 := marshalNoEscape(config[4:9])
	static2 := append(append([]byte{','}, json2[1:len(json2)-1]...), ',')
	json3 := marshalNoEscape(config[10:])
	static3 := append([]byte{','}, json3[1:]...)
	for i := 0; i < limit; i++ {
		var finalJSON bytes.Buffer
		finalJSON.Write(static1)
		finalJSON.WriteString(fmt.Sprint(i))
		finalJSON.Write(static2)
		finalJSON.WriteString(fmt.Sprint(i >> 1))
		finalJSON.Write(static3)
		encoded := base64.StdEncoding.EncodeToString(finalJSON.Bytes())
		digest := sha3.Sum512(append(append([]byte{}, seedBytes...), []byte(encoded)...))
		if bytes.Compare(digest[:diffLen], target) <= 0 {
			return encoded, true
		}
	}
	return "", false
}

// BuildProofToken 求解 PoW 并返回 proof token。
func BuildProofToken(seed, difficulty, userAgent string, scriptSources []string, dataBuild string) (string, error) {
	config := buildPowConfig(userAgent, scriptSources, dataBuild)
	answer, solved := powGenerate(seed, difficulty, config, 500000)
	if !solved {
		return "", fmt.Errorf("failed to solve proof token: difficulty=%s", difficulty)
	}
	return "gAAAAAB" + answer, nil
}

var _ = big.NewInt
var _ = strings.TrimSpace
