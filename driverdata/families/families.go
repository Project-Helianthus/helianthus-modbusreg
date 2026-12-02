// Package families contains the public native Modbus family records.
package families

import "embed"

//go:embed *.json
var records embed.FS

// Records returns detached JSON family records in file-name order.
func Records() [][]byte {
	entries, err := records.ReadDir(".")
	if err != nil {
		panic(err)
	}
	out := make([][]byte, 0, len(entries))
	for _, entry := range entries {
		raw, err := records.ReadFile(entry.Name())
		if err != nil {
			panic(err)
		}
		out = append(out, raw)
	}
	return out
}
