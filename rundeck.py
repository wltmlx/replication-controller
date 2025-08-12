#!/usr/bin/env python3
import os
import sys
import json
import shlex
import subprocess
from typing import Tuple

def eprint(*args, **kwargs):
    print(*args, file=sys.stderr, **kwargs)

def getenv_bool(name: str, default: bool) -> bool:
    v = os.getenv(name)
    if v is None:
        return default
    return v.lower() in ("1", "true", "yes", "y", "on")

def run(cmd: str, check: bool = True) -> Tuple[int, str, str]:
    eprint(f"[exec] {cmd}")
    p = subprocess.Popen(
        shlex.split(cmd),
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    out, err = p.communicate()
    if check and p.returncode != 0:
        eprint(out)
        eprint(err)
        raise subprocess.CalledProcessError(p.returncode, cmd, output=out, stderr=err)
    return p.returncode, out, err

def build_skopeo_copy_cmd(src: str, dest: str, all_arch: bool, src_user: str, src_pass: str,
                          dest_user: str, dest_pass: str, src_tls_verify: bool, dest_tls_verify: bool) -> str:
    parts = ["skopeo", "copy"]
    if all_arch:
        parts.append("--all")
    # TLS flags
    parts.append(f"--src-tls-verify={'true' if src_tls_verify else 'false'}")
    parts.append(f"--dest-tls-verify={'true' if dest_tls_verify else 'false'}")
    # Credentials
    if src_user and src_pass:
        parts.append(f"--src-creds={shlex.quote(src_user)}:{shlex.quote(src_pass)}")
    if dest_user and dest_pass:
        parts.append(f"--dest-creds={shlex.quote(dest_user)}:{shlex.quote(dest_pass)}")
    # final args
    parts.append(f"docker://{src}")
    parts.append(f"docker://{dest}")
    return " ".join(parts)

def skopeo_inspect_digest(ref: str) -> str:
    # Read digest for logging/provenance
    cmd = f"skopeo inspect --raw docker://{ref}"
    code, out, err = run(cmd, check=False)
    if code != 0:
        # fallback to non-raw inspect to at least confirm readable
        code2, out2, err2 = run(f"skopeo inspect docker://{ref}", check=False)
        if code2 != 0:
            eprint(f"Failed to inspect {ref}: {err or err2}")
            return ""
        try:
            data = json.loads(out2)
            digest = data.get("Digest", "")
            return digest
        except Exception:
            return ""
    # When using --raw, the digest isn’t printed directly; use standard inspect instead
    code3, out3, err3 = run(f"skopeo inspect docker://{ref}", check=False)
    if code3 == 0:
        try:
            data = json.loads(out3)
            return data.get("Digest", "")
        except Exception:
            return ""
    return ""

def main():
    # Rundeck options arrive as RD_OPTION_<name> environment variables for script steps.
    # Ensure your job options are named: src_image, dest_image, all
    src_image = os.getenv("RD_OPTION_SRC_IMAGE", "").strip()
    dest_image = os.getenv("RD_OPTION_DEST_IMAGE", "").strip()
    all_opt = os.getenv("RD_OPTION_ALL", "true").strip().lower()

    if not src_image or not dest_image:
        eprint("Missing required options: src_image and dest_image.")
        sys.exit(2)

    all_arch = all_opt in ("1", "true", "yes", "y", "on")

    # Credentials from environment (configure Rundeck secure options/environment variables)
    src_user = os.getenv("DOCKERHUB_USER", "")
    src_pass = os.getenv("DOCKERHUB_PASS", "")
    dest_user = os.getenv("ART_USER", "")
    dest_pass = os.getenv("ART_PASS", "")

    # TLS behavior (default verify true)
    src_tls_verify = getenv_bool("SOURCE_TLS_VERIFY", True)
    dest_tls_verify = getenv_bool("DEST_TLS_VERIFY", True)

    # Optional debug
    skopeo_debug = getenv_bool("SKOPEO_DEBUG", False)
    if skopeo_debug:
        os.environ["TMPDIR"] = os.getenv("TMPDIR", "/tmp")
        eprint("[debug] SKOPEO_DEBUG enabled")

    eprint(f"[info] Mirroring {src_image} -> {dest_image}  (all_arch={all_arch})")

    # Optional: pre-inspect source digest (for logging)
    src_digest = skopeo_inspect_digest(src_image)
    if src_digest:
        eprint(f"[info] Source digest: {src_digest}")

    # Build and run skopeo copy
    cmd = build_skopeo_copy_cmd(
        src_image, dest_image, all_arch,
        src_user, src_pass, dest_user, dest_pass,
        src_tls_verify, dest_tls_verify
    )
    try:
        code, out, err = run(cmd, check=True)
        if out:
            eprint(out)
        if err:
            eprint(err)
    except subprocess.CalledProcessError as ex:
        eprint(f"[error] skopeo copy failed with code {ex.returncode}")
        eprint(ex.stderr or "")
        sys.exit(ex.returncode)

    # Inspect destination for resulting digest (provenance)
    dest_digest = skopeo_inspect_digest(dest_image)
    if dest_digest:
        print(json.dumps({
            "status": "success",
            "src_image": src_image,
            "src_digest": src_digest,
            "dest_image": dest_image,
            "dest_digest": dest_digest
        }))
    else:
        print(json.dumps({
            "status": "success",
            "src_image": src_image,
            "src_digest": src_digest,
            "dest_image": dest_image
        }))

if __name__ == "__main__":
    try:
        main()
    except KeyboardInterrupt:
        eprint("Interrupted")
        sys.exit(130)
