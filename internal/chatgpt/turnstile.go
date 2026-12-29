package chatgpt

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"strconv"
	"strings"
	"time"
)

type orderedMap struct {
	keys   []string
	values map[string]any
}

func newOrderedMap() *orderedMap {
	return &orderedMap{values: map[string]any{}}
}

func (o *orderedMap) add(key string, value any) {
	if _, ok := o.values[key]; !ok {
		o.keys = append(o.keys, key)
	}
	o.values[key] = value
}

var turnstileSpecial = map[string]string{
	"window.Math":            "[object Math]",
	"window.Reflect":         "[object Reflect]",
	"window.performance":     "[object Performance]",
	"window.localStorage":    "[object Storage]",
	"window.Object":          "function Object() { [native code] }",
	"window.Reflect.set":     "function set() { [native code] }",
	"window.performance.now": "function () { [native code] }",
	"window.Object.create":   "function create() { [native code] }",
	"window.Object.keys":     "function keys() { [native code] }",
	"window.Math.random":     "function random() { [native code] }",
}

func turnstileToString(value any) string {
	switch current := value.(type) {
	case nil:
		return "undefined"
	case float64:
		if current == math.Trunc(current) {
			return strconv.FormatFloat(current, 'f', 1, 64)
		}
		return strconv.FormatFloat(current, 'g', -1, 64)
	case string:
		if special, ok := turnstileSpecial[current]; ok {
			return special
		}
		return current
	case []any:
		allString := true
		parts := make([]string, 0, len(current))
		for _, item := range current {
			text, ok := item.(string)
			if !ok {
				allString = false
				break
			}
			parts = append(parts, text)
		}
		if allString {
			return strings.Join(parts, ",")
		}
	}
	return fmt.Sprint(value)
}

func xorString(text, key string) string {
	if key == "" {
		return text
	}
	runes := []rune(text)
	keyRunes := []rune(key)
	for index := range runes {
		runes[index] = runes[index] ^ keyRunes[index%len(keyRunes)]
	}
	return string(runes)
}

type turnstileVM struct {
	process     map[int]any
	result      string
	start       time.Time
	queueFrames []turnstileQueueFrame
}

type turnstileQueueFrame struct {
	restore any
	after   func()
}

func (vm *turnstileVM) get(key any) any {
	if index, ok := toIntIndex(key); ok {
		return vm.process[index]
	}
	return nil
}

func (vm *turnstileVM) set(key any, value any) {
	if index, ok := toIntIndex(key); ok {
		vm.process[index] = value
	}
}

func toIntIndex(value any) (int, bool) {
	switch current := value.(type) {
	case float64:
		return int(current), true
	case int:
		return current, true
	case int64:
		return int(current), true
	}
	return 0, false
}

func toFloatValue(value any) float64 {
	switch current := value.(type) {
	case float64:
		return current
	case int:
		return float64(current)
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(current), 64)
		if err == nil {
			return parsed
		}
	}
	return 0
}

func jsProp(obj any, key any) any {
	switch current := obj.(type) {
	case *orderedMap:
		return current.values[turnstileToString(key)]
	case map[string]any:
		return current[turnstileToString(key)]
	case []any:
		index, ok := toIntIndex(key)
		if ok && index >= 0 && index < len(current) {
			return current[index]
		}
		return nil
	case string:
		keyText := turnstileToString(key)
		if keyText == "location" && current == "window.document" {
			return "https://chatgpt.com/"
		}
		if keyText != "" && keyText != "undefined" && keyText != "None" {
			return current + "." + keyText
		}
	}
	return nil
}

func (vm *turnstileVM) callTarget(target any, args []any) any {
	if name, ok := target.(string); ok {
		switch name {
		case "window.performance.now":
			return (float64(time.Since(vm.start).Nanoseconds()) + rand.Float64()) / 1e6
		case "window.Object.create":
			return newOrderedMap()
		case "window.Object.keys":
			if len(args) > 0 {
				switch first := args[0].(type) {
				case string:
					if first == "window.localStorage" {
						return []any{"STATSIG_LOCAL_STORAGE_INTERNAL_STORE_V4", "STATSIG_LOCAL_STORAGE_STABLE_ID", "client-correlated-secret", "oai/apps/capExpiresAt", "oai-did", "STATSIG_LOCAL_STORAGE_LOGGING_REQUEST", "UiState.isNavigationCollapsed.1"}
					}
				case *orderedMap:
					keys := make([]any, 0, len(first.keys))
					for _, key := range first.keys {
						keys = append(keys, key)
					}
					return keys
				case map[string]any:
					keys := make([]any, 0, len(first))
					for key := range first {
						keys = append(keys, key)
					}
					return keys
				}
			}
		case "window.Math.random":
			return rand.Float64()
		case "window.Reflect.set":
			if len(args) >= 3 {
				switch container := args[0].(type) {
				case *orderedMap:
					container.add(turnstileToString(args[1]), args[2])
					return true
				case map[string]any:
					container[turnstileToString(args[1])] = args[2]
					return true
				}
			}
		}
		return nil
	}
	if fn, ok := target.(func(args ...any) any); ok {
		return fn(args...)
	}
	return nil
}

func (vm *turnstileVM) runQueue(limit int) error {
	steps := 0
	for {
		queue, ok := vm.process[9].([]any)
		if !ok || len(queue) == 0 {
			if len(vm.queueFrames) == 0 {
				return nil
			}
			last := len(vm.queueFrames) - 1
			frame := vm.queueFrames[last]
			vm.queueFrames = vm.queueFrames[:last]
			vm.process[9] = frame.restore
			if frame.after != nil {
				frame.after()
			}
			continue
		}
		steps++
		if steps > limit {
			return fmt.Errorf("turnstile_vm_step_limit")
		}
		token := queue[0]
		vm.process[9] = queue[1:]
		items, ok := token.([]any)
		if !ok || len(items) == 0 {
			continue
		}
		index, ok := toIntIndex(items[0])
		if !ok {
			continue
		}
		switch fn := vm.process[index].(type) {
		case func(args ...any) any:
			_ = fn(items[1:]...)
		case func():
			fn()
		}
	}
}

func SolveTurnstileToken(dx, p string) string {
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(dx))
	if err != nil {
		return ""
	}
	plain := xorString(string(decoded), p)
	var tokenList []any
	if json.Unmarshal([]byte(plain), &tokenList) != nil {
		return ""
	}
	vm := &turnstileVM{process: map[int]any{}, start: time.Now()}
	vm.process[9] = tokenList
	vm.process[10] = "window"
	vm.process[16] = p
	vm.process[1] = func(args ...any) any {
		if len(args) < 2 {
			return nil
		}
		vm.set(args[0], xorString(turnstileToString(vm.get(args[0])), turnstileToString(vm.get(args[1]))))
		return nil
	}
	vm.process[2] = func(args ...any) any {
		if len(args) >= 2 {
			vm.set(args[0], args[1])
		}
		return nil
	}
	vm.process[3] = func(args ...any) any {
		if len(args) >= 1 {
			vm.result = base64.StdEncoding.EncodeToString([]byte(turnstileToString(vm.get(args[0]))))
		}
		return nil
	}
	vm.process[5] = func(args ...any) any {
		if len(args) < 2 {
			return nil
		}
		current := vm.get(args[0])
		incoming := vm.get(args[1])
		if list, ok := current.([]any); ok {
			vm.set(args[0], append(append([]any{}, list...), incoming))
			return nil
		}
		_, currentString := current.(string)
		_, currentFloat := current.(float64)
		_, incomingString := incoming.(string)
		_, incomingFloat := incoming.(float64)
		if currentString || currentFloat || incomingString || incomingFloat {
			vm.set(args[0], turnstileToString(current)+turnstileToString(incoming))
			return nil
		}
		vm.set(args[0], "NaN")
		return nil
	}
	vm.process[6] = func(args ...any) any {
		if len(args) >= 3 {
			vm.set(args[0], jsProp(vm.get(args[1]), vm.get(args[2])))
		}
		return nil
	}
	vm.process[7] = func(args ...any) any {
		if len(args) < 1 {
			return nil
		}
		values := make([]any, 0, len(args)-1)
		for _, arg := range args[1:] {
			values = append(values, vm.get(arg))
		}
		vm.callTarget(vm.get(args[0]), values)
		return nil
	}
	vm.process[8] = func(args ...any) any {
		if len(args) >= 2 {
			vm.set(args[0], vm.process[int(toFloatValue(args[1]))])
		}
		return nil
	}
	vm.process[11] = func(args ...any) any {
		if len(args) >= 1 {
			vm.set(args[0], nil)
		}
		return nil
	}
	vm.process[12] = func(args ...any) any {
		if len(args) >= 1 {
			vm.set(args[0], vm.process)
		}
		return nil
	}
	vm.process[13] = func(args ...any) any {
		if len(args) < 2 {
			return nil
		}
		vm.callTarget(vm.get(args[1]), args[2:])
		return nil
	}
	vm.process[14] = func(args ...any) any {
		if len(args) >= 2 {
			var value any
			if json.Unmarshal([]byte(turnstileToString(vm.process[int(toFloatValue(args[1]))])), &value) == nil {
				vm.set(args[0], value)
			}
		}
		return nil
	}
	vm.process[15] = func(args ...any) any {
		if len(args) >= 2 {
			encoded, _ := json.Marshal(vm.process[int(toFloatValue(args[1]))])
			vm.set(args[0], string(encoded))
		}
		return nil
	}
	vm.process[17] = func(args ...any) any {
		if len(args) < 2 {
			return nil
		}
		values := make([]any, 0, len(args)-2)
		for _, arg := range args[2:] {
			values = append(values, vm.get(arg))
		}
		vm.set(args[0], vm.callTarget(vm.get(args[1]), values))
		return nil
	}
	vm.process[18] = func(args ...any) any {
		if len(args) >= 1 {
			raw, _ := base64.StdEncoding.DecodeString(turnstileToString(vm.process[int(toFloatValue(args[0]))]))
			vm.set(args[0], string(raw))
		}
		return nil
	}
	vm.process[19] = func(args ...any) any {
		if len(args) >= 1 {
			vm.set(args[0], base64.StdEncoding.EncodeToString([]byte(turnstileToString(vm.process[int(toFloatValue(args[0]))]))))
		}
		return nil
	}
	vm.process[20] = func(args ...any) any {
		if len(args) >= 3 && fmt.Sprint(vm.get(args[0])) == fmt.Sprint(vm.get(args[1])) {
			if fn, ok := vm.get(args[2]).(func(args ...any) any); ok {
				fn(args[3:]...)
			}
		}
		return nil
	}
	vm.process[21] = func(args ...any) any {
		if len(args) >= 4 {
			delta := toFloatValue(vm.get(args[0])) - toFloatValue(vm.get(args[1]))
			if math.Abs(delta) > math.Abs(toFloatValue(vm.get(args[2]))) {
				if fn, ok := vm.get(args[3]).(func(args ...any) any); ok {
					fn(args[4:]...)
				}
			}
		}
		return nil
	}
	vm.process[22] = func(args ...any) any {
		if len(args) >= 2 {
			previous := vm.process[9]
			vm.process[9] = args[1]
			vm.queueFrames = append(vm.queueFrames, turnstileQueueFrame{
				restore: previous,
				after:   func() { vm.set(args[0], "None") },
			})
		}
		return nil
	}
	vm.process[23] = func(args ...any) any {
		if len(args) >= 2 && vm.get(args[0]) != nil {
			if fn, ok := vm.get(args[1]).(func(args ...any) any); ok {
				fn(args[2:]...)
			}
		}
		return nil
	}
	vm.process[24] = func(args ...any) any {
		if len(args) >= 3 {
			vm.set(args[0], jsProp(vm.get(args[1]), vm.get(args[2])))
		}
		return nil
	}
	vm.process[25] = func(args ...any) any { return nil }
	vm.process[26] = func(args ...any) any { return nil }
	vm.process[27] = func(args ...any) any {
		if len(args) < 2 {
			return nil
		}
		current := vm.get(args[0])
		incoming := vm.get(args[1])
		if list, ok := current.([]any); ok {
			filtered := make([]any, 0, len(list))
			removed := false
			for _, item := range list {
				if !removed && fmt.Sprint(item) == fmt.Sprint(incoming) {
					removed = true
					continue
				}
				filtered = append(filtered, item)
			}
			vm.set(args[0], filtered)
			return nil
		}
		vm.set(args[0], toFloatValue(current)-toFloatValue(incoming))
		return nil
	}
	vm.process[28] = func(args ...any) any { return nil }
	vm.process[29] = func(args ...any) any {
		if len(args) >= 3 {
			vm.set(args[0], toFloatValue(vm.get(args[1])) < toFloatValue(vm.get(args[2])))
		}
		return nil
	}
	vm.process[30] = func(args ...any) any {
		if len(args) < 4 {
			return nil
		}
		captureKeys, isArray := args[2].([]any)
		queue := args[2]
		if isArray {
			queue = args[3]
		}
		queueCopy := append([]any{}, queue.([]any)...)
		vm.set(args[0], func(callArgs ...any) any {
			previous := vm.process[9]
			if isArray {
				for index, key := range captureKeys {
					if index < len(callArgs) {
						vm.set(key, callArgs[index])
					}
				}
			}
			vm.process[9] = append([]any{}, queueCopy...)
			vm.queueFrames = append(vm.queueFrames, turnstileQueueFrame{restore: previous})
			return nil
		})
		return nil
	}
	vm.process[33] = func(args ...any) any {
		if len(args) >= 3 {
			vm.set(args[0], toFloatValue(vm.get(args[1]))*toFloatValue(vm.get(args[2])))
		}
		return nil
	}
	vm.process[34] = func(args ...any) any {
		if len(args) >= 2 {
			vm.set(args[0], vm.get(args[1]))
		}
		return nil
	}
	if err := vm.runQueue(20000); err != nil {
		return ""
	}
	return vm.result
}
