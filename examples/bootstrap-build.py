"""Create the locked build input for the repository's example-only CI run."""
import hashlib
import io
import json
import os
from pathlib import Path
from zipfile import ZipFile

plugin = {
    "id": "example-admin-note",
    "name": "Example admin note",
    "version": "1.0.0",
    "author": "Sub2API Ops contributors",
    "upstream": ">= 0.2.25, < 0.3.0",
    "rollback_safe": True,
    "operations": [{"type": "add", "file": "ADMIN-NOTE.md", "target": "docs/ADMIN-NOTE.md"}],
}
archive = io.BytesIO()
with ZipFile(archive, "w") as package:
    package.writestr("manifest.json", json.dumps(plugin))
    package.writestr("ADMIN-NOTE.md", Path("examples/ADMIN-NOTE.md").read_bytes())
contents = archive.getvalue()

build_id = os.environ["BUILD_ID"]
lock = {
    "id": build_id,
    "upstream": os.environ["REQUEST_UPSTREAM"],
    "release": {
        "tag": "v0.2.25",
        "commit": os.environ["REQUEST_REVISION"],
        "published": "2026-11-24T03:21:08Z",
    },
    "plugins": [dict(plugin, sha256=hashlib.sha256(contents).hexdigest(), enabled=True, policy="strict")],
    "platform": "linux/amd64",
    "sandbox_image": os.environ["SANDBOX_IMAGE"],
    "build_args": {
        "GOPROXY": "https://proxy.golang.org,direct",
        "GOSUMDB": "sum.golang.org",
        "NPM_CONFIG_REGISTRY": "https://registry.npmjs.org",
    },
}

folder = Path("build-inputs")
folder.mkdir(exist_ok=True)
with ZipFile(folder / f"{build_id}.zip", "w") as bundle:
    bundle.writestr("lock.json", json.dumps(lock))
    bundle.writestr(f"plugins/{plugin['id']}.zip", contents)
