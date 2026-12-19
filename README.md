# jev-trans

日本語と英語の双方向の制約ベース翻訳。原文を解析して候補を生成し、候補を
対象言語で再解析して原文と照合する。曖昧な箇所の判断には Jev
（OpenCode Zen 経由、`jev-1.13-free`）を使うが、必須ではない。

## 使い方

Go 1.24 以上。外部依存なし。

```sh
go build ./cmd/jevtrans
./jevtrans serve --addr 127.0.0.1:8080   # WebUI: http://127.0.0.1:8080
./jevtrans translate --text "太郎が花子に本を渡した。"
./jevtrans translate --text "Taro gave a book to Hanako." --src en --tgt ja
```

他に `trace` / `ontology` / `lex` / `version` サブコマンドがある
（`./jevtrans help`）。

`OPENCODE_API_KEY` を設定すると Jev を呼ぶ。未設定の場合は決定論的な
prior で判断し、ネットワーク要求は行わない。

## 現在の到達点

`OPENCODE_API_KEY` 未設定（決定論的 prior のみ）で `corpus/bench/` の4 suite を
測った結果（2026-12-19）。参照訳との一致率ではなく、候補が選ばれた文と
等価性が証明できた文の数。

| suite | 文数 | 候補選択 | 等価性証明 |
| --- | ---: | ---: | ---: |
| synthetic | 28 | 17 | 0 |
| modern | 20 | 3 | 0 |
| conversation | 20 | 0 | 0 |
| literary | 76 | 1 | 0 |

再現: `go build -o jevtrans ./cmd/jevtrans && python3 tools/stages.py --bench`

出力例（同じく API キー未設定）:

- 太郎が花子に本を渡した。 → Taro gave a book to Hanako.
- 私は毎朝コーヒーを飲みます。 → I drink a coffee.（「毎朝」が落ちる）
- この本はとても面白かったです。 → 候補なし

## ライセンス

[Apache License 2.0](LICENSE)（[NOTICE](NOTICE) も参照）
