"""Build the pipe-only Linux arm64 decoder. The adapter owns HTTP and PulseAudio."""
import hashlib
import os
from pathlib import Path
import shutil
import subprocess
import sys

work = Path(sys.argv[1]).resolve()
target = work / "linux-arm64@as09a"
(target / "bin").mkdir(parents=True)
source = "https://ffmpeg.org/releases/ffmpeg-7.1.2.tar.xz"
archive = work / "ffmpeg.tar.xz"
if cache := os.getenv("AS09A_FFMPEG_SOURCE"):
    shutil.copyfile(cache, archive)
else:
    subprocess.run(["curl", "-fsSL", "--proto", "=https", "--retry", "3",
                    "--max-time", "180", "-o", archive, source], check=True)
if hashlib.sha256(archive.read_bytes()).hexdigest() != "089bc60fb59d6aecc5d994ff530fd0dcb3ee39aa55867849a2bbc4e555f9c304":
    raise ValueError("Unexpected FFmpeg source")
subprocess.run(["tar", "-xJf", archive, "-C", work], check=True)
src = work / "ffmpeg-7.1.2"
if binary := os.getenv("AS09A_LOCAL_FFMPEG"):
    # Local cross-build, e.g. clang + musl on macOS.
    if os.getenv("CI"):
        raise ValueError("Use the source build on CI")
    decoder = Path(binary)
else:
    subprocess.run(["./configure", "--arch=aarch64", "--target-os=linux",
                    "--enable-cross-compile", "--cross-prefix=aarch64-linux-gnu-",
                    "--extra-ldflags=-static", "--disable-autodetect", "--disable-everything",
                    "--disable-network", "--disable-doc", "--disable-debug", "--disable-ffprobe",
                    "--disable-ffplay", "--disable-avdevice", "--disable-swscale", "--disable-postproc",
                    "--disable-iconv", "--enable-small", "--enable-protocol=pipe",
                    "--enable-demuxer=aac,mp3,mov,ogg,wav,mpegts,flac,matroska",
                    "--enable-parser=aac,mpegaudio,opus,flac,vorbis",
                    "--enable-decoder=aac,mp3,mp3float,opus,pcm_s16le,pcm_s24le,vorbis,flac",
                    "--enable-encoder=pcm_s16le", "--enable-muxer=pcm_s16le",
                    "--enable-filter=aresample,aformat,atrim,anull"], cwd=src, check=True)
    subprocess.run(["make", "-j4", "ffmpeg"], cwd=src, check=True)
    decoder = src / "ffmpeg"
if decoder.read_bytes()[:5] != b"\x7fELF\x02" or decoder.read_bytes()[18:20] != b"\xb7\0":
    raise ValueError("Expected Linux arm64 executable")
shutil.copyfile(decoder, target / "bin/ffmpeg")
(target / "bin/ffmpeg").chmod(0o700)
shutil.copyfile(src / "COPYING.LGPLv2.1", target / "FFmpeg.LGPLv2.1")
