# dopdb 性能测试

**日期：** 2026-12-30 · **分支：** `v0.3`（HEAD `8d49723` + 暂存的 v0.3 补丁，未提交）

## 环境

| | |
|---|---|
| 机器 | Apple Silicon arm64，8 核，16 GiB，macOS 27.3.1（服务器、负载客户端、Redis 同机共享 CPU，非隔离基准机） |
| 存储 | Redis 8.10.1（`127.0.0.1:6666`，Redis 协议替代品，**非 KVRocks**） |
| Go 引擎 | `bin/stress serve`，Go 1.24.5，`:8091` |
| TS 引擎 | `tsx ts/stress/server.ts`，Node v26.15.1，`:8092` |
| 数据集 | 50 用户 × 50 文档 = 2,500 文档，命名空间 `stress` |
| 负载 | 同一 `cmd/stress load` 二进制驱动两引擎，9 个场景 × 并发 {4, 16, 64}，每格 10 s（`mix` 为 8 个子场景 × 10 s = 80 s），两引擎顺序执行 |

## 方法与异常说明

`bench/run-all.sh` 的 Go 半程完成（54 份报告）。TS 半程在脚本内失败：Go 服务端播种后未写命名空间的 layout 元数据，TS 的 `checkLayout` 拒绝接管未标记的命名空间（`LayoutError`）。因此 TS 半程改用等价手动流程重跑：先 `DEL stress:*` 清空命名空间，再单独起 TS 服务端并运行 `bench/run.sh bench/results ts …`（27 份报告），条件与 Go 半程一致。`bench/results/go_before_*` 为历史文件，本次未重跑。

## Go 微基准

`DOPDB_TEST_KVROCKS_URI=redis://127.0.0.1:6666 go test -run '^$' -bench . -benchmem -benchtime 1s -count=1 .`

| Benchmark | ns/op | B/op | allocs/op |
|---|---:|---:|---:|
| BenchmarkFindSelective | 10,996,498 | 4,980,729 | 140,701 |
| BenchmarkFindRegex | 12,582,619 | 5,311,585 | 160,766 |
| BenchmarkCountAll | 24,610 | 304 | 9 |
| BenchmarkCountFiltered | 10,558,182 | 4,672,682 | 120,698 |
| BenchmarkFindWideMatchSmallLimit | 14,519,387 | 6,729,219 | 140,893 |
| BenchmarkFindEmptyFilterPage | 4,981,470 | 664,875 | 20,471 |
| BenchmarkFindSortedTopN | 32,276,044 | 18,564,539 | 500,606 |
| BenchmarkFindByID | 29,893 | 2,608 | 38 |

## 负载矩阵吞吐（ops/s，10 s 窗口）

由 `bench/report.py` 从 `bench/results/*.json` 生成。

| scenario | c | Go ops/s | TS ops/s | Go/TS |
|---|---|---|---|---|
| crud | 4 | 12,191 | 16,521 | 0.74x |
| crud | 16 | 12,166 | 18,512 | 0.66x |
| crud | 64 | 8,160 (22 err) | 20,763 | 0.39x |
| find | 4 | 302 | 7,524 | 0.04x |
| find | 16 | 691 | 9,064 | 0.08x |
| find | 64 | 701 | 8,769 | 0.08x |
| fanout | 4 | 546 | 12,353 | 0.04x |
| fanout | 16 | 616 | 12,043 | 0.05x |
| fanout | 64 | 678 | 13,694 | 0.05x |
| list | 4 | 22,154 | 20,167 | 1.10x |
| list | 16 | 38,828 | 21,414 | 1.81x |
| list | 64 | 40,405 | 22,731 | 1.78x |
| zset | 4 | 20,278 | 17,197 | 1.18x |
| zset | 16 | 29,937 | 19,729 | 1.52x |
| zset | 64 | 30,757 | 8,370 | 3.67x |
| set | 4 | 20,033 | 3,610 | 5.55x |
| set | 16 | 31,172 | 13,025 | 2.39x |
| set | 64 | 33,008 | 19,004 | 1.74x |
| str | 4 | 21,247 | 17,220 | 1.23x |
| str | 16 | 33,346 | 21,703 | 1.54x |
| str | 64 | 40,933 | 23,494 | 1.74x |
| incr | 4 | 4,951 | 13,528 | 0.37x |
| incr | 16 | 4,452 | 17,797 | 0.25x |
| incr | 64 | 3,159 (15 err) | 18,513 | 0.17x |
| mix | 4 | 12,671 | 14,800 | 0.86x |
| mix | 16 | 20,498 | 18,463 | 1.11x |
| mix | 64 | 22,665 (25 err) | 19,426 | 1.17x |

## c64 逐操作延迟（ms）

| op | Go p50 | Go p99 | TS p50 | TS p99 |
|---|---|---|---|---|
| strget | 1.1 | 5.0 | 2.3 | 4.2 |
| strset | 1.1 | 5.0 | 2.3 | 4.2 |
| llen | 1.1 | 5.0 | 2.3 | 5.0 |
| lpush | 1.1 | 5.1 | 2.3 | 5.1 |
| lpop | 1.1 | 5.0 | 2.3 | 5.1 |
| smembers | 1.4 | 6.0 | 3.0 | 5.3 |
| sismember | 1.3 | 5.8 | 3.0 | 5.3 |
| sadd | 1.3 | 5.8 | 3.0 | 5.3 |
| scard | 1.3 | 5.8 | 3.0 | 5.2 |
| zscore | 1.5 | 8.2 | 2.7 | 5.9 |
| zrange | 1.6 | 8.5 | 2.7 | 5.9 |
| zadd | 1.5 | 8.1 | 2.7 | 5.6 |
| zincrby | 1.5 | 8.0 | 2.7 | 5.8 |
| hincrby | 5.8 | 155 | 3.0 | 9.5 |
| hset | 8.6 | 221 | 4.0 | 8.4 |
| hget | 0.3 | 1.6 | 2.6 | 5.8 |
| hsetnx | 0.3 | 1.6 | 2.7 | 6.1 |
| hexists | 0.3 | 1.5 | 2.6 | 5.8 |
| count | 76.5 | 256 | 3.6 | 9.3 |
| find | 81.9 | 277 | 7.2 | 11.4 |
| hlen | 78.7 | 230 | 3.2 | 5.3 |
| hgetall | 80.5 | 241 | 5.0 | 7.3 |
| hkeys | 75.8 | 228 | 3.2 | 5.3 |
| findone | 81.4 | 272 | 7.1 | 11.5 |

## 总计

| engine | runs | requests | errors |
|---|---|---|---|
| Go | 27 | 8,587,355 | 62 |
| TS | 27 | 7,984,151 | 0 |

Go 的 62 个错误全部在 c64：`crud` 22、`incr` 15、`mix` 25。TS 全程 0 错误。

## 观察

- 原生类型（list / zset / set / str）与单文档读（hget / hexists / hsetnx）：Go 在 c64 占优，hget p50 0.3 ms。
- 集合级读（find / fanout / count / hlen / hgetall / hkeys / findone）：本次 Go 明显慢于 TS，p50 约 76–82 ms 对 3–7 ms，吞吐仅为 TS 的 0.04–0.08×。写入类（hset / hincrby）在 c64 的 p99 也偏高（155–221 ms）。
- 每个数据点仅跑一次，未做重复取中位数；同机共享 CPU 时波动会放大，读作量级与相对关系即可。

## 复现

```bash
redis-server --port 6666 --save '' --appendonly no &   # 或本地 KVRocks
bash bench/run-all.sh        # Go 半程；TS 半程需先清空 stress 命名空间（见上）
DOPDB_TEST_KVROCKS_URI=redis://127.0.0.1:6666 \
  go test -run '^$' -bench . -benchmem -benchtime 1s -count=1 .
python3 bench/report.py
```
