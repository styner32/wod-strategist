#/bin/bash

set -e
set -x

train/.venv/bin/python train/run.py train
train/.venv/bin/python train/run.py train-temporal
train/.venv/bin/python train/run.py train-counter
train/.venv/bin/python train/run.py count-bout --use-onnx