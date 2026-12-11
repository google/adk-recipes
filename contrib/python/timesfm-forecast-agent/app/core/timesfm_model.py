# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""TimesFM 2.5 / 3.0 in the agent's own process, on CPU.

  fc = load_forecaster("2.5", {"max_context": 512, "max_horizon": 4,
                               "xreg_mode": "xreg + timesfm",
                               "batch_size": 64, "allow_negative": False})
  out = fc.forecast(contexts, horizon, known=None, past_only=None)
  out["mean"]: [n, horizon]; out["quantiles"]: [n, horizon, 9] (levels 0.1 .. 0.9)

known[i][col] holds len(contexts[i]) + horizon values (history + the forecast
periods); past_only[i][col] holds len(contexts[i]) values (history only).
Arrays with a string/object dtype are treated as categorical. Past-only
columns are never passed as future inputs: TimesFM 2.5 ignores them (it has no
past-only input), TimesFM 3.0 gets them as `past_only_covariates`.

One model per process. load_forecaster() loads nothing: it returns a
Forecaster that holds one run's settings. The first forecast that needs a
TimesFM version loads its weights; every later forecast in the process, from
any Forecaster, reuses them (_MODELS). Model calls are serialised with a
lock, and each call applies its own settings to the shared model without
reloading the weights.

timesfm and torch are imported on that first forecast, never at module
import: uv.lock leaves torch out (pyproject.toml, [tool.uv]), so the tests and
a plain `uv sync` environment do not have it. Loading downloads the
checkpoint from Hugging Face into the huggingface_hub cache ($HF_HOME/hub,
default ~/.cache/huggingface/hub) unless it is there already.

License: TimesFM 2.5 weights Apache-2.0; TimesFM 3.0 weights
timesfm-non-commercial-license-v1.0.
"""

from __future__ import annotations

import contextlib
import importlib.util
import logging
import math
import re
import threading
import warnings

import numpy as np

from .spec import CHECKPOINTS, LICENCES, MAX_CONTEXT, normalise_version

NAMES = {"2.5": "TimesFM 2.5", "3.0": "TimesFM 3.0"}
# TimesFM 2.5 output patch: max_horizon is rounded up to a multiple of it
OUTPUT_PATCH_2P5 = 128
QUANTILE_HEAD_2P5 = 1024  # continuous quantile head limit for max_horizon
# target + covariate channels per series (checkpoint max variates)
MAX_CHANNELS_3P0 = 32
MAX_CATEGORICAL_LEVELS = 6  # one-hot levels per categorical covariate on 3.0
INSTALL_HINT = (
    "Run `uv sync`, then install CPU-only PyTorch with "
    "`uv pip install --torch-backend cpu torch==2.15.0` (uv.lock leaves "
    "torch out; see pyproject.toml)."
)


class TimesFMMissing(ImportError):
    """TimesFM (or torch) is not installed; the message says how to install it."""


def install_problem() -> str:
    """What is missing to run TimesFM here; "" when it is installed.

    Looks the packages up without importing them.
    """
    for package in ("timesfm", "torch"):
        if importlib.util.find_spec(package) is None:
            return f"{package} is not installed. {INSTALL_HINT}"
    return ""


# huggingface_hub notices about not having a token ("set a HF_TOKEN ...",
# unauthenticated requests, implicit token use). The TimesFM weights are
# public, so these only confuse the user. Errors (and exceptions) are never
# filtered, so a failed download is still reported.
_HF_NOISE = re.compile(
    r"HF_TOKEN|unauthenticated|implicit(ly)?\b.*\btoken|higher rate limit",
    re.I,
)


class _HFNoiseFilter(logging.Filter):
    def filter(self, record: logging.LogRecord) -> bool:
        if record.levelno >= logging.ERROR:
            return True
        try:
            return not _HF_NOISE.search(record.getMessage())
        except Exception:  # pylint: disable=broad-except
            return True


_HF_FILTER = _HFNoiseFilter()


def quiet_hf_hub() -> None:
    """Silence the Hugging Face token / rate-limit notices; idempotent."""
    for pattern in (
        r".*HF_TOKEN.*",
        r".*unauthenticated.*",
        r".*higher rate limit.*",
    ):
        warnings.filterwarnings("ignore", message=pattern)
    with contextlib.suppress(Exception):
        from huggingface_hub.utils import logging as hf_logging

        # makes sure the library's own handler exists before we filter it
        hf_logging.get_logger()
    lib = logging.getLogger("huggingface_hub")
    for target in [lib, *lib.handlers, *logging.getLogger().handlers]:
        if _HF_FILTER not in target.filters:
            target.addFilter(_HF_FILTER)


def _import_timesfm(version: str):
    quiet_hf_hub()
    try:
        import timesfm
    except ImportError as e:
        raise TimesFMMissing(
            f"TimesFM is not installed in this Python environment ({e}). "
            f"{INSTALL_HINT}"
        ) from e
    needed = (
        "TimesFM_2p5_200M_torch" if version == "2.5" else "TimesFM3Forecaster"
    )
    if not hasattr(timesfm, needed):
        raise TimesFMMissing(
            f"The installed timesfm package has no {needed} (TimesFM "
            f"{version}): PyTorch is missing. {INSTALL_HINT}"
        )
    return timesfm


def is_categorical(values) -> bool:
    return np.asarray(values).dtype.kind in "OUSb"


def _numeric(values) -> np.ndarray:
    arr = np.asarray(values, dtype=float)
    return np.nan_to_num(arr, nan=0.0, posinf=0.0, neginf=0.0)


def _strings(values) -> list[str]:
    return [
        "" if v is None or (isinstance(v, float) and math.isnan(v)) else str(v)
        for v in values
    ]


def _chunks(n: int, size: int):
    size = max(1, int(size))
    return [list(range(s, min(n, s + size))) for s in range(0, n, size)]


def _validate_horizon(horizon) -> int:
    if isinstance(horizon, bool):
        raise ValueError(f"horizon must be an integer >= 1 (got {horizon!r}).")
    h = int(horizon)
    if h != horizon or h < 1:
        raise ValueError(f"horizon must be at least 1 (got {horizon!r}).")
    return h


def _empty_forecast(horizon: int) -> dict[str, np.ndarray]:
    return {
        "mean": np.empty((0, horizon), dtype=float),
        "quantiles": np.empty((0, horizon, 9), dtype=float),
    }


def _check_lengths(contexts, horizon, known, past_only):
    for i, ctx in enumerate(contexts):
        for col, arr in sorted((known[i] if known else {}).items()):
            if len(arr) != len(ctx) + horizon:
                raise ValueError(
                    f"known-in-advance covariate '{col}' for series {i} has "
                    f"{len(arr)} values; expected {len(ctx) + horizon} "
                    "(history + horizon)"
                )
        for col, arr in sorted((past_only[i] if past_only else {}).items()):
            if len(arr) != len(ctx):
                raise ValueError(
                    f"past-only covariate '{col}' for series {i} has "
                    f"{len(arr)} values; expected {len(ctx)} (history only)"
                )


class _Base:
    version = "2.5"

    def __init__(self, settings: dict):
        self.settings = dict(settings or {})
        self.name = NAMES[self.version]
        self.checkpoint = CHECKPOINTS[self.version]
        self.licence = LICENCES[self.version]
        self._configure()

    def reconfigure(self, settings: dict) -> None:
        """Apply another run's settings without reloading the weights."""
        self.settings = dict(settings or {})
        self._configure()

    def _configure(self) -> None:
        self.max_context = int(self.settings.get("max_context", 512))
        if self.max_context < 1 or self.max_context > MAX_CONTEXT[self.version]:
            raise ValueError(
                f"max_context must be between 1 and "
                f"{MAX_CONTEXT[self.version]} for {self.name} (got "
                f"{self.max_context})."
            )
        self.batch_size = max(1, int(self.settings.get("batch_size", 64)))
        self.allow_negative = bool(self.settings.get("allow_negative", False))

    def _trim(self, contexts, horizon, known, past_only):
        """Keep the last max_context history values; trim covariates the same way."""
        ctxs, kn, po = [], [], []
        for i, raw in enumerate(contexts):
            ctx = np.asarray(raw, dtype=float)
            keep = min(len(ctx), self.max_context)
            drop = len(ctx) - keep
            ctxs.append(
                np.nan_to_num(ctx[drop:], nan=0.0, posinf=0.0, neginf=0.0)
            )
            kn.append(
                {
                    c: np.asarray(v)[drop:]
                    for c, v in (known[i] if known else {}).items()
                }
            )
            po.append(
                {
                    c: np.asarray(v)[drop:]
                    for c, v in (past_only[i] if past_only else {}).items()
                }
            )
        return ctxs, kn, po


class TimesFM25(_Base):
    """TimesFM 2.5 (200M, PyTorch).

    forecast(), or forecast_with_covariates() (XReg) when known-in-advance
    covariates are given. Past-only covariates are ignored.
    """

    version = "2.5"

    def __init__(self, settings: dict):
        super().__init__(settings)
        self._tfm = _import_timesfm("2.5")
        self.model = self._tfm.TimesFM_2p5_200M_torch.from_pretrained(
            self.checkpoint, torch_compile=False
        )
        self._compiled: tuple[int, bool] | None = None

    def _configure(self) -> None:
        super()._configure()
        horizon = max(1, int(self.settings.get("max_horizon", 1)))
        self.max_horizon = int(
            math.ceil(horizon / OUTPUT_PATCH_2P5) * OUTPUT_PATCH_2P5
        )
        if self.max_horizon > QUANTILE_HEAD_2P5:
            raise ValueError(
                f"TimesFM 2.5 supports horizons up to {QUANTILE_HEAD_2P5} "
                f"periods (got {horizon})."
            )
        if self.max_context + self.max_horizon > MAX_CONTEXT["2.5"]:
            self.max_context = MAX_CONTEXT["2.5"] - self.max_horizon
        self.xreg_mode = str(self.settings.get("xreg_mode") or "xreg + timesfm")
        if self.xreg_mode not in ("xreg + timesfm", "timesfm + xreg"):
            raise ValueError(
                "xreg_mode must be 'xreg + timesfm' or 'timesfm + xreg' "
                f"(got {self.xreg_mode!r})."
            )
        compile_cfg = (self.max_context, self.max_horizon, self.allow_negative)
        if compile_cfg != getattr(self, "_compile_cfg", None):
            self._compile_cfg = compile_cfg
            # recompile with the new context / horizon on the next call
            self._compiled = None

    def _compile(self, batch: int, backcast: bool) -> None:
        key = (int(batch), bool(backcast))
        if key == self._compiled:
            return
        self.model.compile(
            self._tfm.ForecastConfig(
                max_context=self.max_context,
                max_horizon=self.max_horizon,
                normalize_inputs=True,
                use_continuous_quantile_head=True,
                force_flip_invariance=True,
                infer_is_positive=not self.allow_negative,
                fix_quantile_crossing=True,
                return_backcast=bool(backcast),
                per_core_batch_size=int(batch),
            )
        )
        self._compiled = key

    def forecast(self, contexts, horizon, known=None, past_only=None) -> dict:
        horizon = _validate_horizon(horizon)
        if horizon > self.max_horizon:
            raise ValueError(
                f"horizon {horizon} is longer than max_horizon "
                f"{self.max_horizon}"
            )
        if len(contexts) == 0:
            return _empty_forecast(horizon)
        _check_lengths(contexts, horizon, known, past_only)
        ctxs, kn, _ = self._trim(contexts, horizon, known, None)
        cols = sorted(kn[0]) if kn and kn[0] else []
        out_q = []
        for idx in _chunks(len(ctxs), self.batch_size):
            if cols:
                num, cat = {}, {}
                for col in cols:
                    if is_categorical(kn[idx[0]][col]):
                        cat[col] = [_strings(kn[i][col]) for i in idx]
                    else:
                        num[col] = [_numeric(kn[i][col]).tolist() for i in idx]
                self._compile(len(idx), True)
                _, quants = self.model.forecast_with_covariates(
                    inputs=[ctxs[i].tolist() for i in idx],
                    dynamic_numerical_covariates=num or None,
                    dynamic_categorical_covariates=cat or None,
                    xreg_mode=self.xreg_mode,
                    normalize_xreg_target_per_input=True,
                    ridge=0.0,
                    force_on_cpu=True,
                )
                q = np.stack(
                    [np.asarray(x, dtype=float)[:horizon] for x in quants]
                )
            else:
                self._compile(len(idx), False)
                _, q = self.model.forecast(
                    horizon=horizon, inputs=[ctxs[i].copy() for i in idx]
                )
                # last `horizon` steps (robust to a backcast)
                q = np.asarray(q, dtype=float)[:, -horizon:, :]
            out_q.append(q)
        # [n, horizon, 10]: index 0 = mean, 1..9 = P10..P90
        q = np.concatenate(out_q, axis=0)
        return {"mean": q[:, :, 0], "quantiles": q[:, :, 1:10]}


class TimesFM30(_Base):
    """TimesFM 3.0 (PyTorch).

    predict_batch() with past_future_covariates (known in advance) and
    past_only_covariates (history only). Categorical covariates are one-hot
    encoded.
    """

    version = "3.0"

    def __init__(self, settings: dict):
        super().__init__(settings)
        self._tfm = _import_timesfm("3.0")
        self._loaded_batch_size = self.batch_size
        self.model = self._tfm.TimesFM3Forecaster.from_pretrained(
            self.checkpoint,
            device="cpu",
            per_core_batch_size=self._loaded_batch_size,
        )

    @staticmethod
    def _levels(blocks, n_ctx) -> list[str]:
        """Most frequent categories in the HISTORY part only (ties by name)."""
        counts: dict[str, int] = {}
        for arr in blocks:
            for v in _strings(list(arr[:n_ctx])):
                counts[v] = counts.get(v, 0) + 1
        return sorted(counts, key=lambda v: (-counts[v], v))[
            :MAX_CATEGORICAL_LEVELS
        ]

    def _channels(self, rows, idx, cols, ctx_lens, n_channels: int):
        """rows[i][col] -> (per series float array [n_channels, len], used, new_n_channels)."""
        if not cols:
            return None, [], n_channels
        per_series: dict[int, list[np.ndarray]] = {i: [] for i in idx}
        used = []
        for col in cols:
            if is_categorical(rows[idx[0]][col]):
                levels = self._levels(
                    [rows[i][col] for i in idx], min(ctx_lens[i] for i in idx)
                )
                blocks = {
                    i: (
                        np.stack(
                            [
                                (
                                    np.array(_strings(list(rows[i][col]))) == lv
                                ).astype(float)
                                for lv in levels
                            ]
                        )
                        if levels
                        else np.zeros((1, len(rows[i][col])))
                    )
                    for i in idx
                }
            else:
                blocks = {i: _numeric(rows[i][col])[None, :] for i in idx}
            n_new = blocks[idx[0]].shape[0]
            if n_channels + n_new > MAX_CHANNELS_3P0:
                continue
            n_channels += n_new
            used.append(col)
            for i in idx:
                per_series[i].append(blocks[i])
        if not used:
            return None, [], n_channels
        return (
            [np.concatenate(per_series[i], axis=0) for i in idx],
            used,
            n_channels,
        )

    def forecast(self, contexts, horizon, known=None, past_only=None) -> dict:
        horizon = _validate_horizon(horizon)
        if len(contexts) == 0:
            return _empty_forecast(horizon)
        _check_lengths(contexts, horizon, known, past_only)
        ctxs, kn, po = self._trim(contexts, horizon, known, past_only)
        kcols = sorted(kn[0]) if kn and kn[0] else []
        pcols = sorted(po[0]) if po and po[0] else []
        leak = sorted(set(kcols) & set(pcols))
        if leak:
            raise ValueError(
                f"columns {leak} were given both as known-in-advance and "
                "past-only"
            )
        ctx_lens = [len(c) for c in ctxs]
        effective_batch = min(self.batch_size, self._loaded_batch_size)
        out_q = []
        for idx in _chunks(len(ctxs), effective_batch):
            n_channels = 1
            pf, _, n_channels = self._channels(
                kn, idx, kcols, ctx_lens, n_channels
            )
            pco, _, _ = self._channels(po, idx, pcols, ctx_lens, n_channels)
            outs = list(
                self.model.predict_batch(
                    contexts=[ctxs[i] for i in idx],
                    horizon=horizon,
                    past_only_covariates=pco,
                    past_future_covariates=pf,
                    return_quantiles=True,
                    make_positive=not self.allow_negative,
                )
            )
            out_q.append(
                np.stack(
                    [
                        np.asarray(o.quantiles, dtype=float)[:horizon, :9]
                        for o in outs
                    ]
                )
            )
        # [n, horizon, 9]: P10..P90; the point forecast is P50
        q = np.concatenate(out_q, axis=0)
        return {"mean": q[:, :, 4].copy(), "quantiles": q}


# ---------------------------------------------------------------------------
# One model per process
# ---------------------------------------------------------------------------

# version -> the loaded TimesFM25 / TimesFM30. Per-version locks guard loading
# and serialise calls for each version independently.
_MODELS: dict = {}
_LOCKS: dict[str, threading.Lock] = {
    "2.5": threading.Lock(),
    "3.0": threading.Lock(),
}


def _shared_model(version: str, settings: dict):
    """The process's model for `version`, set up for `settings`.

    The first call for a version loads the weights; later calls only apply
    the settings. The caller holds _LOCKS[version].
    """
    model = _MODELS.get(version)
    if model is None:
        model = (TimesFM25 if version == "2.5" else TimesFM30)(settings)
        _MODELS[version] = model
    else:
        model.reconfigure(settings)
    return model


class Forecaster:
    """TimesFM for one run: its settings, on the model the process shares.

    Same forecast() contract as TimesFM25 / TimesFM30. Nothing is loaded
    before the first forecast.
    """

    def __init__(self, version: str, settings: dict):
        self.version = normalise_version(version)
        self.settings = dict(settings or {})
        self.name = NAMES[self.version]

    def forecast(self, contexts, horizon, known=None, past_only=None) -> dict:
        with _LOCKS[self.version]:
            model = _shared_model(self.version, self.settings)
            return model.forecast(
                contexts, horizon, known=known, past_only=past_only
            )


def load_forecaster(version: str, settings: dict) -> Forecaster:
    """TimesFM `version` ("2.5" or "3.0") for one run, on the local CPU.

    settings["versions"], when given, lists the versions this deployment
    offers (TIMESFM_VERSIONS); another version is refused. The weights are
    not loaded here but by the first forecast.
    """
    version = normalise_version(version)
    settings = dict(settings or {})
    offered = settings.pop("versions", None)
    if offered is not None and version not in offered:
        raise ValueError(
            f"TimesFM {version} is not available in this deployment "
            f"(TIMESFM_VERSIONS has {', '.join(offered) or 'none'})."
        )
    return Forecaster(version, settings)
