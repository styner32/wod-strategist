#!/bin/bash

set -euo pipefail
set -x

COUNTER_META="train/data/1/models/counter_reviewed.json"
BEFORE_MTIME=""
if [ -f "$COUNTER_META" ]; then
  BEFORE_MTIME="$(train/.venv/bin/python -c 'import os,sys; print(os.stat(sys.argv[1]).st_mtime_ns)' "$COUNTER_META")"
fi

train/.venv/bin/python train/run.py train
train/.venv/bin/python train/run.py train-temporal
train/.venv/bin/python train/run.py train-counter

if [ ! -f "$COUNTER_META" ]; then
  echo "연속 카운터 학습 보류 · 이전 모델 기준 count-bout 자동 실행을 생략합니다."
  exit 0
fi

AFTER_MTIME="$(train/.venv/bin/python -c 'import os,sys; print(os.stat(sys.argv[1]).st_mtime_ns)' "$COUNTER_META")"
if [ "$BEFORE_MTIME" = "$AFTER_MTIME" ]; then
  echo "연속 카운터 학습 보류 · 이전 모델 기준 count-bout 자동 실행을 생략합니다."
  exit 0
fi

HAS_ONNX="$(train/.venv/bin/python -c 'import json,pathlib,sys; p=pathlib.Path(sys.argv[1]); d=json.loads(p.read_text()); ox=((d.get("artifacts") or {}).get("onnx") or ""); print("1" if ox and (p.parent/ox).is_file() else "0")' "$COUNTER_META")"
if [ "$HAS_ONNX" = "1" ]; then
  train/.venv/bin/python train/run.py count-bout --use-onnx
else
  train/.venv/bin/python train/run.py count-bout
fi
