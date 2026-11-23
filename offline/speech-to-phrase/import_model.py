"""Import a local copy of the Russian archive into the Compose model volume."""

from pathlib import Path
import sys
import tarfile
from tempfile import TemporaryDirectory

sys.path.insert(0, "/usr/src/src")
import models

root = Path("/data/models")
target = root / "stt_ru_conformer_ctc_large"
root.mkdir(parents=True, exist_ok=True)
if target.exists():
    raise SystemExit(f"Model directory already exists: {target}")

with TemporaryDirectory(dir=root) as temporary:
    staging = Path(temporary)
    with tarfile.open("/model.tar.gz") as archive:
        models._extract_safely(archive, staging)
    model = models._find_model_dir(staging)
    if not all((model / name).is_file() for name in ("model.onnx", "tokens.json")):
        raise SystemExit("The archive does not contain the Russian CTC model.")
    model.rename(target)

print(f"Model imported: {target}")
