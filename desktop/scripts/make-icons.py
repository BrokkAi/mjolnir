#!/usr/bin/env python3
"""Draw the desktop app's icon and write every file the packager needs.

    python3 desktop/scripts/make-icons.py

The art is defined here, as SVG, and rendered with ImageMagick (`magick`, built
with librsvg). Run it after changing the art and commit what it writes under
desktop/build/:

    icon.icns    macOS. The tile sits inside Apple's icon grid (824 of 1024
                 pixels, with a shadow), because macOS does not shape or pad
                 an app's icon itself.
    icon.ico     Windows: the installer, the executable and the taskbar.
    icons/*.png  Linux, one file per size, which is how electron-builder
                 installs them into the hicolor theme.
    icon.png     1024 pixels. The window icon on Linux, and the preview.

Windows and Linux show the icon as it is, so there the tile fills the canvas.
Sizes of 48 pixels and under use a plainer drawing: the grip, the bolt and the
glow turn to noise when they are a pixel wide.
"""

import struct
import subprocess
import sys
import tempfile
from pathlib import Path

BUILD = Path(__file__).resolve().parent.parent / "build"

# The hammer, upright, in a 1000-unit box: a cut-corner head in signal red on
# a steel handle, the mark the web viewer's icon already uses.
HEAD = "M276 200H724L780 256V414L724 470H276L220 414V256Z"
HEAD_TOP = "M276 200H724L780 256H220Z"
HEAD_BOTTOM = "M220 414H780L724 470H276Z"
HANDLE = "M452 470H548V792H452Z"
POMMEL = "M436 780H564V836L544 856H456L436 836Z"
BOLT = "M532 236L452 346H506L470 434L560 316H504Z"


def hammer(detail: bool) -> str:
    grip = ""
    bolt = ""
    if detail:
        bands = "".join(
            f'<path d="M452 {y}L548 {y - 34}V{y - 10}L452 {y + 24}Z"/>' for y in (620, 672, 724, 776)
        )
        grip = f'<g fill="#2a2e3a" opacity="0.85" clip-path="url(#handle)">{bands}</g>'
        bolt = f'<path d="{BOLT}" fill="#fff4e8" opacity="0.94"/>'
    return f"""
    <path d="{HANDLE}" fill="url(#steel)"/>
    {grip}
    <path d="M452 470H548V506H452Z" fill="#000" opacity="0.32"/>
    <path d="{POMMEL}" fill="url(#steel)"/>
    <path d="M436 780H564V796H436Z" fill="#fff" opacity="0.35"/>
    <path d="{HEAD}" fill="url(#red)"/>
    <path d="{HEAD_TOP}" fill="#fff" opacity="0.22"/>
    <path d="{HEAD_BOTTOM}" fill="#000" opacity="0.26"/>
    <path d="M220 256H246V414H220ZM754 256H780V414H754Z" fill="#000" opacity="0.14"/>
    {bolt}"""


def svg(*, inset: float, radius: float, tile_shadow: bool, detail: bool) -> str:
    size = 1024 - 2 * inset
    scale = size / 1000 * (1.0 if detail else 1.08)
    # Turned 35 degrees, the hammer's box is off centre; (-62, 66) puts it back.
    place = (
        f"translate({inset + size / 2} {inset + size / 2}) scale({scale}) "
        f"translate(-62 66) rotate(35) translate(-500 -500)"
    )
    tile = f'x="{inset}" y="{inset}" width="{size}" height="{size}" rx="{radius}"'
    glow = f'<rect {tile} fill="url(#glow)"/>' if detail else ""
    under = (
        f'<rect {tile} fill="#000" opacity="0.45" filter="url(#tileShadow)"/>' if tile_shadow else ""
    )
    return f"""<svg xmlns="http://www.w3.org/2000/svg" width="1024" height="1024" viewBox="0 0 1024 1024">
  <defs>
    <linearGradient id="tile" x1="0" y1="0" x2="0" y2="1">
      <stop offset="0" stop-color="#262b38"/><stop offset="1" stop-color="#090a0f"/>
    </linearGradient>
    <radialGradient id="glow" cx="0.62" cy="0.34" r="0.62">
      <stop offset="0" stop-color="#ff4a3a" stop-opacity="0.34"/>
      <stop offset="1" stop-color="#ff4a3a" stop-opacity="0"/>
    </radialGradient>
    <linearGradient id="red" x1="0" y1="0" x2="0" y2="1">
      <stop offset="0" stop-color="#ff6250"/><stop offset="1" stop-color="#d8261d"/>
    </linearGradient>
    <linearGradient id="steel" x1="0" y1="0" x2="1" y2="0">
      <stop offset="0" stop-color="#eef1f6"/><stop offset="0.5" stop-color="#b9bec9"/>
      <stop offset="1" stop-color="#7d8390"/>
    </linearGradient>
    <clipPath id="handle"><path d="{HANDLE}"/></clipPath>
    <clipPath id="tileClip"><rect {tile}/></clipPath>
    <filter id="tileShadow" x="-20%" y="-20%" width="140%" height="140%">
      <feOffset dy="12"/><feGaussianBlur stdDeviation="14"/>
    </filter>
    <filter id="drop" x="-30%" y="-30%" width="160%" height="160%">
      <feOffset dx="0" dy="18" in="SourceAlpha"/><feGaussianBlur stdDeviation="20"/>
      <feComponentTransfer><feFuncA type="linear" slope="0.55"/></feComponentTransfer>
      <feMerge><feMergeNode/><feMergeNode in="SourceGraphic"/></feMerge>
    </filter>
  </defs>
  {under}
  <rect {tile} fill="url(#tile)"/>
  {glow}
  <g clip-path="url(#tileClip)">
    <g filter="url(#drop)"><g transform="{place}">{hammer(detail)}</g></g>
  </g>
  <rect x="{inset + 3}" y="{inset + 3}" width="{size - 6}" height="{size - 6}" rx="{radius - 3}"
        fill="none" stroke="#fff" stroke-opacity="0.10" stroke-width="6"/>
</svg>
"""


def render(art: str, px: int, out: Path) -> None:
    with tempfile.NamedTemporaryFile("w", suffix=".svg") as source:
        source.write(art)
        source.flush()
        subprocess.run(
            ["magick", "-background", "none", "-density", str(72 * px / 1024), source.name,
             "-resize", f"{px}x{px}", "-strip", f"PNG32:{out}"],
            check=True,
        )


def icns(entries: list[tuple[bytes, Path]], out: Path) -> None:
    body = b"".join(
        kind + struct.pack(">I", 8 + len(data)) + data for kind, data in ((k, p.read_bytes()) for k, p in entries)
    )
    out.write_bytes(b"icns" + struct.pack(">I", 8 + len(body)) + body)


def main() -> int:
    (BUILD / "icons").mkdir(parents=True, exist_ok=True)

    def plain(px: int) -> str:
        return svg(inset=0, radius=228, tile_shadow=False, detail=px > 48)

    def mac(px: int) -> str:
        return svg(inset=100, radius=186, tile_shadow=True, detail=px > 48)

    for px in (16, 24, 32, 48, 64, 128, 256, 512):
        render(plain(px), px, BUILD / "icons" / f"{px}x{px}.png")
    render(plain(1024), 1024, BUILD / "icon.png")

    with tempfile.TemporaryDirectory() as scratch:
        tmp = Path(scratch)
        ico_sizes = (16, 24, 32, 48, 64, 128, 256)
        subprocess.run(
            ["magick", *(str(BUILD / "icons" / f"{px}x{px}.png") for px in ico_sizes), str(BUILD / "icon.ico")],
            check=True,
        )
        # The PNG-carrying entry types; ic11 to ic14 are the @2x ones.
        kinds = ((b"ic11", 32), (b"ic12", 64), (b"ic07", 128), (b"ic13", 256),
                 (b"ic08", 256), (b"ic14", 512), (b"ic09", 512), (b"ic10", 1024))
        entries = []
        for kind, px in kinds:
            path = tmp / f"mac-{px}.png"
            if not path.exists():
                render(mac(px), px, path)
            entries.append((kind, path))
        icns(entries, BUILD / "icon.icns")
        render(mac(1024), 1024, tmp / "mac.png")
        if len(sys.argv) > 1:  # a directory to leave the macOS preview in
            (Path(sys.argv[1]) / "icon-mac.png").write_bytes((tmp / "mac.png").read_bytes())
    return 0


if __name__ == "__main__":
    sys.exit(main())
