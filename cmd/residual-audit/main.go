// Command residual-audit 是纯合成存储块映射的只读退役复核工具。
//
// 它只在内存中构造/解析合成结构，从不打开或枚举任何真实盘符；
// 默认报告写到标准输出，-out 仅在调用者显式指定时写当前工作区文件。
package main

import (
	"flag"
	"fmt"
	"os"

	"example.invalid/local-fixture/residual"
)

func main() {
	mapName := flag.String("map", "all", "合成映射选择: A | B | large | all")
	format := flag.String("format", "text", "输出格式: text | json")
	out := flag.String("out", "", "可选：把报告写入该工作区文件路径（不指定则只输出到 stdout）")
	scale := flag.Int64("large-scale", 1, "large 映射的逻辑空间放大倍数（用于证明读计数与逻辑空间无关）")
	flag.Parse()

	var cats []*Catalog
	for _, c := range selectMaps(*mapName, *scale) {
		cats = append(cats, c)
	}
	if len(cats) == 0 {
		fmt.Fprintf(os.Stderr, "未知 -map %q（可选 A|B|large|all）\n", *mapName)
		os.Exit(2)
	}

	var text string
	for i, c := range cats {
		// 小图（A、B）启用朴素逐字节参考表交叉验证；大图禁止逐字节遍历。
		useNaive := c.Name != "large-sparse-misaligned"
		rep := residual.BuildReport(c, useNaive)
		if *format == "json" {
			data, err := rep.JSON()
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			text += string(data) + "\n"
		} else {
			if i > 0 {
				text += "\n"
			}
			text += rep.Text()
		}
	}

	if *out != "" {
		// 显式指定的工作区文件写入，不涉及任何卷/盘符探测。
		if err := os.WriteFile(*out, []byte(text), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "报告已写入 %s\n", *out)
		return
	}
	fmt.Print(text)
}

// Catalog 类型别名仅为保持 main 内选择函数签名可读。
type Catalog = residual.Catalog

func selectMaps(name string, scale int64) []*Catalog {
	switch name {
	case "A":
		return []*Catalog{residual.FixtureA()}
	case "B":
		return []*Catalog{residual.FixtureB()}
	case "large":
		return []*Catalog{residual.FixtureLarge(scale)}
	default:
		return residual.AllCatalogs()
	}
}
