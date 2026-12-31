"""Rank local LLMmap templates for a completed account-eval JSON export."""

import argparse
import json
import math
import os
import sys
from pathlib import Path


def rank(export, detector):
    run = export["run"]
    if run.get("parent_id") or run["status"] not in ("completed", "completed_with_errors"):
        raise ValueError("请导出已结束的原始批次")
    queries = list(detector.queries)
    probes = {i: q["prompt"] for i, q in enumerate(run["suite"]["questions"])
              if q.get("benchmark") == "llmmap"}
    if len(probes) != 8 or len(set(queries)) != 8 or sorted(probes.values()) != sorted(queries):
        raise ValueError("需要与本地分类器完全一致的 8 道 LLMmap 题")
    by_account = {a["id"]: {} for a in run["accounts"]}
    for result in export["results"]:
        index = result["question"]
        if index not in probes:
            continue
        rows = by_account[result["account_id"]]
        if probes[index] in rows or result["run_id"] != run["id"]:
            raise ValueError("发现重复或跨批次的回答")
        rows[probes[index]] = result

    reports = []
    for account_id, rows in by_account.items():
        record = {"account_id": account_id}
        reports.append(record)
        models = {r.get("model") for r in rows.values()}
        if len(rows) != 8 or any(r["status"] != "completed" or not r.get("answer", "").strip()
                                 for r in rows.values()):
            record["error"] = "样本不完整"
            continue
        if len(models) != 1 or not all(models):
            record["error"] = "模型映射不一致"
            continue
        record["model"] = next(iter(models))
        distances = [float(d) for d in detector([rows[q]["answer"] for q in queries])]
        if not distances or not all(math.isfinite(d) for d in distances):
            raise ValueError("本地模板距离无效")
        record["nearest"] = [
            {"model": detector.label_map[i], "distance": distances[i]}
            for i in sorted(range(len(distances)), key=distances.__getitem__)[:3]
        ]
    return reports


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("export", type=Path)
    parser.add_argument("--repo", type=Path, required=True, help="本地 LLMmap 0.2 仓库")
    args = parser.parse_args()
    repo = args.repo.resolve()
    if not (repo / "LLMmap/inference.py").is_file():
        parser.error("未找到 LLMmap/inference.py")
    os.environ["HF_HUB_OFFLINE"] = "1"
    os.environ["TRANSFORMERS_OFFLINE"] = "1"
    sys.path.insert(0, str(repo))
    from LLMmap.inference import load_LLMmap

    _, detector = load_LLMmap(str(repo / "data/pretrained_models/default"), device="cpu", verbose=False)
    if not detector.ready:
        parser.error("本地 LLMmap 模板未就绪")
    with args.export.open(encoding="utf-8-sig") as f:
        reports = rank(json.load(f), detector)
    print(json.dumps(reports, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
