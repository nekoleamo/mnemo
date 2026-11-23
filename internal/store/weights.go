package store

import (
	"encoding/json"
	"sort"
)

// weightsMetaKey 排序先验权重的库内键（`bench calibrate --apply` 写它）。
//
// 为什么权重必须进库而不是只靠环境变量：环境变量是"进程级临时开关"，而 MCP 进程
// 根本拿不到用户在 shell 里 source 的那份文件 —— 于是"校准过"和"实际召回用的"
// 是两套数字，校准对线上召回等于无效。写库之后，环境变量退化成临时覆盖。
const weightsMetaKey = "weights_json"

// Weights 读库内权重（没有则返回空 map，不报错）。
func (d *DB) Weights() (map[string]float64, error) {
	v, err := d.MetaGet(weightsMetaKey)
	if err != nil || v == "" {
		return map[string]float64{}, err
	}
	out := map[string]float64{}
	if err := json.Unmarshal([]byte(v), &out); err != nil {
		return map[string]float64{}, err
	}
	return out, nil
}

// SetWeights 用一份完整权重覆盖库内权重（键就是环境变量名，如 MNEMO_PRIOR_NOTE）。
//
// 覆盖而不是合并：校准产物是一整组数字，合并会把上一轮校准里"已经不该生效"的键留下来。
func (d *DB) SetWeights(w map[string]float64) error {
	b, err := json.Marshal(sortKeys(w))
	if err != nil {
		return err
	}
	return d.MetaSet(weightsMetaKey, string(b))
}

// ClearWeights 删掉库内权重（回到代码默认先验）。
func (d *DB) ClearWeights() error { return d.MetaSet(weightsMetaKey, "") }

// sortKeys 按键排序后序列化（同样的权重写出同样的字节，便于 diff 与测试）。
func sortKeys(w map[string]float64) map[string]float64 {
	keys := make([]string, 0, len(w))
	for k := range w {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]float64, len(w))
	for _, k := range keys {
		out[k] = w[k]
	}
	return out
}
