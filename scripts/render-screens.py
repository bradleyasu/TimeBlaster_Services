#!/usr/bin/env python3
"""Render the Timeblaster's television screens: startup, standby, shutdown.

A developer tool, run on a workstation rather than the Pi: it needs Pillow,
numpy and ffmpeg, none of which the Pi has or needs. Its output is committed,
so the Pi only ever copies finished files.

    python3 scripts/render-screens.py            # or: make screens

What it writes:

  deploy/assets/booting.mp4    the startup screen, its bar sweeping, as a loop
                               mpv plays from the moment it starts until the
                               channel list is in
  deploy/assets/booting.png    the same screen, still, for configurations that
                               still name an image
  deploy/assets/no-channel.png standby with nothing selected. The clock, date,
                               next alarm and Wi-Fi state are left out: the
                               daemon draws them live over this
                               (internal/app/standby.go), at positions that
                               must match LAYOUT below
  deploy/assets/standby.png    a plain backdrop, for messages such as "no
                               ambience videos" drawn over it
  deploy/splash/               the screens timeblaster-splash paints straight
                               into the framebuffer before mpv starts and as
                               the system goes down: raw RGB565 (the Pi's
                               16-bit framebuffer format), gzipped, at 1080p
                               and 2160p, plus the startup bar's frames

The startup bar is an indeterminate one -- a segment sweeping back and forth --
because how long a boot takes is not known in advance. A bar that filled would
be a guess presented as a measurement.
"""

import argparse
import gzip
import json
import math
import os
import shutil
import subprocess
import sys
import tempfile

try:
    import numpy as np
    from PIL import Image, ImageDraw, ImageFont
except ImportError as exc:
    sys.exit(f"render-screens needs Pillow and numpy ({exc}). pip install pillow numpy")

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
FONTS = os.path.join(REPO, "deploy", "fonts")
LOGO = os.path.join(REPO, "assets", "brand", "joctv-timeblaster.png")

# The app's palette (internal/web/static/app.css).
BG = (0x14, 0x0A, 0x24)
GLOW = (0x2E, 0x18, 0x52)
GLOW_DIM = (0x22, 0x12, 0x3E)
BG_DIM = (0x0E, 0x06, 0x19)
SURFACE = (0x1F, 0x12, 0x36)
SURFACE_2 = (0x2A, 0x1A, 0x47)
LINE = (0x3A, 0x28, 0x60)
TEXT = (0xF3, 0xEE, 0xFF)
SOFT = (0xC9, 0xBE, 0xE6)
MUTED = (0xA9, 0x9B, 0xC9)
FAINT = (0x6F, 0x62, 0x90)
ACCENT = (0x97, 0xD7, 0x00)
ACCENT_SOFT = (0x2D, 0x34, 0x1C)

# Everything is laid out on a 1920x1080 grid and drawn at a multiple of it.
W, H = 1920, 1080

# The startup bar: a track, and a segment a third of its width sweeping across
# it and back. One sweep each way takes SWEEP seconds.
BAR = {"x": (W - 520) // 2, "y": 742, "w": 520, "h": 10}
BAR_SEGMENT = 0.32
SWEEP = 1.1
FPS = 30

# Where the standby screen's live parts go. internal/app/standby.go draws them
# at these same coordinates; change one, change both.
LAYOUT = {
    "date": (120, 330),            # top-left of the date line
    "clock_baseline": (120, 620),  # baseline-left of the big clock
    "alarm_card": (120, 690, 780, 116),
    "alarm_value": (232, 758),     # baseline-left of the next alarm's text
    "wifi_pill_right": 1800,       # right edge of the Wi-Fi pill
    "wifi_pill_top": 66,
}


def font(name, size):
    return ImageFont.truetype(os.path.join(FONTS, name), size)


# --- Drawing -------------------------------------------------------------------

class Screen:
    """A screen drawn at `scale` times the 1920x1080 layout."""

    def __init__(self, scale, glow=GLOW, base=BG, centre=(0.5, 0.42), spread=(0.62, 0.58)):
        self.s = scale
        self.img = Image.fromarray(radial(W * scale, H * scale, glow, base, centre, spread), "RGB")
        self.d = ImageDraw.Draw(self.img)

    def S(self, v):
        return int(round(v * self.s))

    def text(self, xy, s, fnt, size, fill, anchor="la"):
        f = font(fnt, self.S(size))
        self.d.text((self.S(xy[0]), self.S(xy[1])), s, font=f, fill=fill, anchor=anchor)
        return f.getlength(s) / self.s

    def width(self, s, fnt, size):
        return font(fnt, self.S(size)).getlength(s) / self.s

    def rrect(self, x, y, w, h, r, fill=None, outline=None, width=1):
        self.d.rounded_rectangle([self.S(x), self.S(y), self.S(x + w) - 1, self.S(y + h) - 1],
                                 radius=self.S(r), fill=fill, outline=outline,
                                 width=self.S(width) if outline else 0)

    def logo(self, cx, top, w, opacity=1.0):
        art = Image.open(LOGO).convert("RGBA")
        h = w * art.height / art.width
        art = art.resize((self.S(w), self.S(h)), Image.LANCZOS)
        if opacity < 1:
            a = np.array(art)
            a[..., 3] = (a[..., 3] * opacity).astype(np.uint8)
            art = Image.fromarray(a, "RGBA")
        self.img.paste(art, (self.S(cx - w / 2), self.S(top)), art)

    def icon(self, kind, cx, cy, size, colour):
        """The few icons the screens use, drawn as strokes like the app's."""
        s = self.S
        lw = max(2, s(size * 0.09))
        r = size / 2
        if kind == "moon":
            # A crescent: a disc with a second disc cut out of it.
            m = Image.new("L", (s(size) + 4, s(size) + 4), 0)
            md = ImageDraw.Draw(m)
            md.ellipse([2, 2, s(size) + 1, s(size) + 1], fill=255)
            md.ellipse([s(size * 0.32), -s(size * 0.18), s(size * 1.18), s(size * 0.68)], fill=0)
            layer = Image.new("RGB", m.size, colour)
            self.img.paste(layer, (s(cx - r) - 2, s(cy - r) - 2), m)
        elif kind == "restart":
            box = [s(cx - r), s(cy - r), s(cx + r), s(cy + r)]
            self.d.arc(box, start=-40, end=280, fill=colour, width=lw)
            # Arrowhead at the arc's open end.
            ang = math.radians(-40)
            ex, ey = cx + r * math.cos(ang), cy + r * math.sin(ang)
            hd = size * 0.30
            pts = [(ex + hd * 0.15, ey - hd * 1.05), (ex + hd * 0.85, ey + hd * 0.05), (ex - hd * 0.35, ey + hd * 0.25)]
            self.d.polygon([(s(x), s(y)) for x, y in pts], fill=colour)
        elif kind == "alarm":
            self.d.ellipse([s(cx - r * 0.78), s(cy - r * 0.62), s(cx + r * 0.78), s(cy + r * 0.94)],
                           outline=colour, width=lw)
            self.d.line([s(cx), s(cy - 0.2 * r), s(cx), s(cy + 0.2 * r), s(cx + 0.28 * r), s(cy + 0.42 * r)],
                        fill=colour, width=lw, joint="curve")
            self.d.line([s(cx - r * 0.95), s(cy - r * 0.6), s(cx - r * 0.6), s(cy - r * 0.95)], fill=colour, width=lw)
            self.d.line([s(cx + r * 0.95), s(cy - r * 0.6), s(cx + r * 0.6), s(cy - r * 0.95)], fill=colour, width=lw)

    def array(self):
        return np.array(self.img, dtype=np.uint8)


def radial(w, h, inner, outer, centre, spread):
    """A soft elliptical glow, inner colour at `centre`, outer by the edges."""
    y, x = np.mgrid[0:h, 0:w].astype(np.float32)
    dx = (x / w - centre[0]) / spread[0]
    dy = (y / h - centre[1]) / spread[1]
    t = np.clip(np.sqrt(dx * dx + dy * dy), 0, 1)
    t = t * t * (3 - 2 * t)
    inner = np.array(inner, np.float32)
    outer = np.array(outer, np.float32)
    out = inner[None, None, :] * (1 - t[..., None]) + outer[None, None, :] * t[..., None]
    return np.clip(out + 0.5, 0, 255).astype(np.uint8)


def bar_frame(scr, phase):
    """The startup bar at a phase of 0..1 through one sweep there and back."""
    b = BAR
    scr.rrect(b["x"], b["y"], b["w"], b["h"], b["h"] / 2, fill=LINE)
    seg = b["w"] * BAR_SEGMENT
    # Out and back, easing at each end: a cosine of the phase.
    t = (1 - math.cos(phase * 2 * math.pi)) / 2
    x = b["x"] + t * (b["w"] - seg)
    scr.rrect(x, b["y"], seg, b["h"], b["h"] / 2, fill=ACCENT)


# --- The screens ----------------------------------------------------------------

def startup(scale, phase=0.0):
    scr = Screen(scale)
    scr.logo(W / 2, 140, 720)
    scr.text((W / 2, 690), "Starting up", "SpaceGrotesk-Medium.ttf", 60, TEXT, anchor="ms")
    bar_frame(scr, phase)
    scr.text((W / 2, 820), "Getting your channels ready", "Inter-Regular.ttf", 30, MUTED, anchor="ms")
    scr.text((96, 1010), "Turn the MODE knob for TV, Guide or Ambience", "Inter-Regular.ttf", 26, FAINT, anchor="ls")
    scr.text((W - 96, 1010), "timeblaster.local", "Inter-Regular.ttf", 26, FAINT, anchor="rs")
    return scr


def shutdown(scale):
    scr = Screen(scale, glow=GLOW_DIM, base=BG_DIM, centre=(0.5, 0.45), spread=(0.48, 0.48))
    scr.logo(W / 2, 200, 420, opacity=0.55)
    title = "Shutting down"
    tw = scr.width(title, "SpaceGrotesk-Medium.ttf", 72)
    left = W / 2 - (tw + 78) / 2
    scr.icon("moon", left + 28, 612, 56, ACCENT)
    scr.text((left + 78, 636), title, "SpaceGrotesk-Medium.ttf", 72, TEXT, anchor="ls")
    scr.text((W / 2, 710), "Goodnight! It's safe to unplug", "Inter-Regular.ttf", 34, MUTED, anchor="ms")
    scr.text((W / 2, 760), "once the clock's display goes dark.", "Inter-Regular.ttf", 34, MUTED, anchor="ms")
    return scr


def restart(scale):
    scr = Screen(scale)
    scr.logo(W / 2, 150, 600)
    title = "Restarting"
    tw = scr.width(title, "SpaceGrotesk-Medium.ttf", 72)
    left = W / 2 - (tw + 100) / 2
    scr.d.ellipse([scr.S(left), scr.S(576), scr.S(left + 72), scr.S(648)], fill=ACCENT_SOFT)
    scr.icon("restart", left + 36, 612, 38, ACCENT)
    scr.text((left + 100, 636), title, "SpaceGrotesk-Medium.ttf", 72, TEXT, anchor="ls")
    scr.text((W / 2, 730), "Back in about a minute. Please leave it plugged in.", "Inter-Regular.ttf", 34, MUTED, anchor="ms")
    scr.text((W / 2, 1010), "Your alarms stay set while it restarts", "Inter-Regular.ttf", 26, FAINT, anchor="ms")
    return scr


def no_channel(scale):
    scr = Screen(scale, centre=(0.28, 0.45), spread=(0.55, 0.6))
    scr.logo(225, 36, 270)

    # The next alarm's card. Its value is drawn live.
    x, y, w, h = LAYOUT["alarm_card"]
    scr.rrect(x, y, w, h, 24, fill=SURFACE, outline=LINE, width=1)
    scr.rrect(x + 26, y + 28, 60, 60, 16, fill=SURFACE_2)
    scr.icon("alarm", x + 56, y + 58, 34, ACCENT)
    scr.text((LAYOUT["alarm_value"][0], y + 44), "Next alarm", "Inter-Regular.ttf", 22, MUTED, anchor="ls")

    # The "no channel" card.
    cx, cy, cw, ch = 1000, 330, 800, 420
    scr.rrect(cx, cy, cw, ch, 36, fill=SURFACE, outline=LINE, width=1)
    kx, ky, kr = cx + 116, cy + 120, 60
    scr.d.ellipse([scr.S(kx - kr), scr.S(ky - kr), scr.S(kx + kr), scr.S(ky + kr)],
                  fill=SURFACE_2, outline=LINE, width=scr.S(3))
    scr.rrect(kx - 3, ky - kr + 12, 6, 38, 3, fill=ACCENT)
    scr.text((cx + 210, cy + 106), "No channel", "SpaceGrotesk-Bold.ttf", 60, TEXT, anchor="ls")
    scr.text((cx + 210, cy + 170), "selected", "SpaceGrotesk-Bold.ttf", 60, TEXT, anchor="ls")
    lines = [[("Turn the ", SOFT, "Inter-Regular.ttf"), ("CHANNEL", ACCENT, "Inter-Bold.ttf"),
              (" knob to start", SOFT, "Inter-Regular.ttf")],
             [("watching, or pick a channel in", SOFT, "Inter-Regular.ttf")],
             [("the Timeblaster app.", SOFT, "Inter-Regular.ttf")]]
    ly = cy + 280
    for parts in lines:
        lx = cx + 56
        for s, colour, f in parts:
            lx += scr.text((lx, ly), s, f, 34, colour, anchor="ls")
        ly += 50
    scr.text((W - 120, 1010), "timeblaster.local", "Inter-Regular.ttf", 24, FAINT, anchor="rs")
    return scr


def standby_plain(scale):
    scr = Screen(scale)
    scr.logo(W / 2, 220, 720)
    return scr


# --- Output -----------------------------------------------------------------------

def save_png(scr, path, size=(W, H)):
    img = scr.img if scr.img.size == size else scr.img.resize(size, Image.LANCZOS)
    img.save(path, optimize=True)
    print(f"wrote {os.path.relpath(path, REPO)}")


BAYER = (np.array([[0, 8, 2, 10], [12, 4, 14, 6], [3, 11, 1, 9], [15, 7, 13, 5]], np.float32) + 0.5) / 16


def to_rgb565(arr, ox=0, oy=0):
    """RGB888 to little-endian RGB565, ordered-dithered so the glow does not band.

    The dither pattern is anchored to screen coordinates (ox, oy are where `arr`
    sits on the screen), so a region painted later lines up with the screen
    around it instead of shimmering at its edges.
    """
    h, w, _ = arr.shape
    yy = (np.arange(h) + oy) % 4
    xx = (np.arange(w) + ox) % 4
    t = BAYER[yy][:, xx]
    a = arr.astype(np.float32)
    r = np.clip(np.floor(a[..., 0] / 255 * 31 + t), 0, 31).astype(np.uint16)
    g = np.clip(np.floor(a[..., 1] / 255 * 63 + t), 0, 63).astype(np.uint16)
    b = np.clip(np.floor(a[..., 2] / 255 * 31 + t), 0, 31).astype(np.uint16)
    return ((r << 11) | (g << 5) | b).astype("<u2").tobytes()


def write_gz(path, data):
    with gzip.open(path, "wb", compresslevel=9) as f:
        f.write(data)
    print(f"wrote {os.path.relpath(path, REPO)} ({os.path.getsize(path) // 1024} KB)")


def scaled(arr, scale, size):
    if scale * W == size[0]:
        return arr
    return np.array(Image.fromarray(arr, "RGB").resize(size, Image.LANCZOS))


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--assets", default=os.path.join(REPO, "deploy", "assets"))
    ap.add_argument("--splash", default=os.path.join(REPO, "deploy", "splash"))
    ap.add_argument("--preview", help="also write full-size PNG previews of every screen here")
    args = ap.parse_args()
    os.makedirs(args.assets, exist_ok=True)
    os.makedirs(args.splash, exist_ok=True)
    if not shutil.which("ffmpeg"):
        sys.exit("render-screens needs ffmpeg for the startup loop")

    # Drawn at 2160p and scaled down, so 1080p is as crisp as it can be.
    scale = 2
    sizes = [(1920, 1080), (3840, 2160)]

    # Standby screens, for mpv.
    save_png(no_channel(scale), os.path.join(args.assets, "no-channel.png"))
    save_png(standby_plain(scale), os.path.join(args.assets, "standby.png"))
    save_png(startup(scale, 0.0), os.path.join(args.assets, "booting.png"))

    # The startup loop, for mpv: whole sweeps only, so it loops without a jump.
    frames_per_sweep = round(2 * SWEEP * FPS)
    sweeps = 4
    with tempfile.TemporaryDirectory() as tmp:
        for i in range(frames_per_sweep * sweeps):
            phase = (i % frames_per_sweep) / frames_per_sweep
            startup(1, phase).img.save(os.path.join(tmp, f"f{i:04d}.png"))
        out = os.path.join(args.assets, "booting.mp4")
        subprocess.run(["ffmpeg", "-loglevel", "error", "-y", "-framerate", str(FPS),
                        "-i", os.path.join(tmp, "f%04d.png"),
                        "-c:v", "libx264", "-preset", "slow", "-crf", "14", "-tune", "animation",
                        "-pix_fmt", "yuv420p", "-movflags", "+faststart", out], check=True)
        print(f"wrote {os.path.relpath(out, REPO)} ({os.path.getsize(out) // 1024} KB)")

    # Framebuffer screens, for timeblaster-splash.
    meta = {"format": "rgb565le", "fps": FPS, "frames": frames_per_sweep, "sizes": {}}
    full = {"boot": startup(scale, 0.0).array(), "shutdown": shutdown(scale).array(),
            "restart": restart(scale).array()}
    for size in sizes:
        tag = f"{size[0]}x{size[1]}"
        k = size[0] // W
        for name, arr in full.items():
            write_gz(os.path.join(args.splash, f"{name}-{tag}.565.gz"), to_rgb565(scaled(arr, scale, size)))
        # The bar's frames: only its strip of the screen, with a little margin.
        m = 4
        rx, ry = (BAR["x"] - m) * k, (BAR["y"] - m) * k
        rw, rh = (BAR["w"] + 2 * m) * k, (BAR["h"] + 2 * m) * k
        strips = bytearray()
        for i in range(frames_per_sweep):
            arr = scaled(startup(scale, i / frames_per_sweep).array(), scale, size)
            strips += to_rgb565(arr[ry:ry + rh, rx:rx + rw], rx, ry)
        write_gz(os.path.join(args.splash, f"boot-bar-{tag}.565.gz"), bytes(strips))
        meta["sizes"][tag] = {"bar": [rx, ry, rw, rh]}
    with open(os.path.join(args.splash, "splash.json"), "w") as f:
        json.dump(meta, f, indent=2, sort_keys=True)
        f.write("\n")
    print(f"wrote {os.path.relpath(os.path.join(args.splash, 'splash.json'), REPO)}")

    if args.preview:
        os.makedirs(args.preview, exist_ok=True)
        for name, scr in (("startup", startup(1, 0.3)), ("shutdown", shutdown(1)), ("restart", restart(1)),
                          ("no-channel", no_channel(1)), ("standby", standby_plain(1))):
            scr.img.save(os.path.join(args.preview, name + ".png"))


if __name__ == "__main__":
    main()
