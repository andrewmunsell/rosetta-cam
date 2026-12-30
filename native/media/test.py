"""Exercise the private framed protocol, including one uninterrupted decoder.

Run make test with ROSETTA_INTEL_TEST=/dev/dri/renderD128 to require the
same tests on a physical Intel device. The tests never fall back silently.
"""

from functools import lru_cache
from pathlib import Path
import os
import re
from struct import pack, unpack_from
from subprocess import PIPE, run
import unittest


WORKER = Path(__file__).with_name("rosetta-media").resolve()
DEVICE = os.environ.get("ROSETTA_INTEL_TEST")
JPEG, H264, HEVC, TICK, SNAPSHOT, PNG, BACKGROUND, IDR_TICK, CONFIGURE, STILL = range(1, 11)


def message(op, data=b""):
    return pack(">BI", op, len(data)) + data


def configure(fps, width, height):
    return message(CONFIGURE, pack(">BHH", fps, width, height))


def launch(backend, device, data, profile=(320, 180)):
    return run([WORKER, *map(str, profile), "10", "750", backend, device],
               input=data, stdout=PIPE, stderr=PIPE, timeout=20)


def ffmpeg(*args, data=b""):
    return run(["ffmpeg", "-v", "error", "-xerror", "-threads", "1",
                *args, "-threads", "1", "pipe:1"],
               input=data, stdout=PIPE, check=True, timeout=20).stdout


@lru_cache
def fixture(op, size, color="white", count=1, bframes=0, filters=""):
    encode = {
        JPEG: ["-f", "mjpeg"],
        PNG: ["-c:v", "png", "-f", "image2pipe"],
        H264: ["-c:v", "libx264", "-x264-params", "aud=1", "-f", "h264"],
        HEVC: ["-c:v", "libx265", "-x265-params",
               "pools=none:aud=1:frame-threads=1:log-level=error", "-f", "hevc"],
    }
    data = ffmpeg("-f", "lavfi", "-i", f"color={color}:size={size}:rate=10{filters}",
                  "-frames:v", str(count), "-bf", str(bframes), *encode[op])
    if count == 1:
        return [data]
    delimiter = b"\x09" if op == H264 else b"\x46\x01"
    starts = [m.start() for m in re.finditer(b"\x00\x00\x00?\x01" + delimiter, data)]
    assert len(starts) == count, starts
    starts[0] = 0
    starts.append(len(data))
    return [data[a:b] for a, b in zip(starts, starts[1:])]


def grayscale(codec, data):
    return ffmpeg("-f", codec, "-i", "pipe:0", "-pix_fmt", "gray", "-f", "rawvideo", data=data)


class Protocol(unittest.TestCase):
    def test_rejects_bad_input(self):
        for data in [b"\x01", message(0), message(TICK, b"bad"), message(H264),
                     pack(">BI", JPEG, 9 << 20), message(JPEG, b"corrupt"), message(PNG, b"bad"),
                     message(HEVC, b"oops"), message(H264, b"malformed"),
                     message(BACKGROUND, b"bad"), message(STILL, b"bad"), message(IDR_TICK, b"bad"),
                     message(CONFIGURE), message(CONFIGURE, b"x"), configure(0, 320, 180),
                     configure(61, 320, 180), configure(10, 319, 180), configure(10, 320, 0),
                     configure(10, 2162, 2162), configure(10, 3842, 2160), message(STILL + 1)]:
            result = launch("software", "-", data)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(result.stdout, b"")
            self.assertIn(b"media processing failed", result.stderr)

    def test_no_implicit_fallback(self):
        result = launch("intel", "/dev/dri/invalid", message(TICK))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn(b"VA-API device", result.stderr)

    def exchange(self, requests, backend, device, profile=(320, 180)):
        result = launch(backend, device, b"".join(requests), profile)
        self.assertEqual(result.returncode, 0, result.stderr)
        replies = []
        offset = 0
        for request in requests:
            n, = unpack_from(">I", result.stdout, offset)
            if request[0] < TICK or request[0] in (PNG, CONFIGURE):
                self.assertEqual(n, 0)
            offset += 4
            replies.append(result.stdout[offset:offset+n])
            offset += n
        self.assertEqual(len(result.stdout), offset)
        return replies

    def test_independent_png_cards(self):
        # The second PNG must replace the first even at matching dimensions.
        req = []
        for color in ("white", "black"):
            req += [message(PNG, fixture(PNG, "320x180", color)[0]), message(IDR_TICK)]
        for backend, device in [("software", "-")] + ([("intel", DEVICE)] if DEVICE else []):
            with self.subTest(backend=backend):
                frames = self.exchange(req, backend, device)
                raw = grayscale("h264", frames[1] + frames[3])
                self.assertEqual(len(raw), 2 * 320 * 180)
                self.assertGreater(raw[0], 235)
                self.assertLess(raw[320 * 180], 20)

    def test_change_rate_without_new_decoder(self):
        for backend, device in [("software", "-")] + ([("intel", DEVICE)] if DEVICE else []):
            with self.subTest(backend=backend):
                clip = fixture(HEVC, "320x180", count=3)
                req = [message(HEVC, clip[0]), message(TICK), configure(60, 320, 180),
                       message(HEVC, clip[1]), message(TICK), message(HEVC, clip[2]), message(TICK)]
                replies = self.exchange(req, backend, device)
                self.assertEqual(replies[2], b"")
                types = {n[0] & 31 for n in re.split(b"\\x00\\x00\\x00?\\x01", replies[4]) if n}
                self.assertTrue({5, 7, 8}.issubset(types))
                self.assertEqual(len(grayscale("h264", replies[4] + replies[6])), 320 * 180 * 2)

    def test_resize_without_new_decoder(self):
        for backend, device in [("software", "-")] + ([("intel", DEVICE)] if DEVICE else []):
            for codec in (JPEG, H264, HEVC):
                with self.subTest(backend=backend, codec=codec):
                    # The first new picture reuses the previous decode. The
                    # next inter picture needs its old decoder references.
                    clip = fixture(codec, "640x360", count=1 if codec == JPEG else 2)
                    req = [message(codec, clip[0]), message(TICK), configure(10, 640, 360),
                           message(TICK), message(codec, clip[-1]), message(TICK)]
                    out = self.exchange(req, backend, device)
                    self.assertEqual(len(grayscale("h264", out[1])), 320 * 180)
                    self.assertEqual(len(grayscale("h264", out[3] + out[5])), 2 * 640 * 360)

    def test_matching_software_frames(self):
        # Matching dimensions can still require letterboxing. Alternate with
        # square-pixel frames and repeat each surface across two video ticks.
        for op in (H264, HEVC):
            with self.subTest(op=op):
                req = []
                for filters in ("", ",setsar=2", ""):
                    frame = fixture(op, "320x180", filters=filters)[0]
                    req += [message(op, frame), message(TICK), message(TICK)]
                raw = grayscale("h264", b"".join(self.exchange(req, "software", "-")))
                self.assertEqual(len(raw), 6 * 320 * 180)
                for i in range(6):
                    start = i * 320 * 180
                    self.assertGreater(raw[start + 90 * 320 + 160], 220)
                    top = raw[start + 10 * 320 + 160]
                    if i in (2, 3):
                        self.assertLess(top, 30)
                    else:
                        self.assertGreater(top, 220)

    def test_request_keyframe(self):
        for backend, device in [("software", "-")] + ([("intel", DEVICE)] if DEVICE else []):
            with self.subTest(backend=backend):
                req = [message(H264, fixture(H264, "320x180")[0])]
                req += [message(op) for op in (TICK, TICK, IDR_TICK, TICK)]
                frames = self.exchange(req, backend, device)[1:]
                for i, frame in enumerate(frames):
                    nals = {nal[0] & 31 for nal in re.split(b"\\x00\\x00\\x00?\\x01", frame) if nal}
                    if i in (0, 2):
                        self.assertTrue({5, 7, 8}.issubset(nals), nals)
                    else:
                        self.assertIn(1, nals)
                self.assertEqual(len(grayscale("h264", b"".join(frames[2:]))), 320 * 180 * 2)

    def test_portrait_output(self):
        for profile in [(2162, 2162), (3842, 1080), (1080, 3842)]:
            self.assertEqual(launch("software", "-", b"", profile).returncode, 2)
        req = [message(H264, fixture(H264, "360x640")[0]), message(TICK), message(BACKGROUND)]
        for backend, device in [("software", "-")] + ([("intel", DEVICE)] if DEVICE else []):
            with self.subTest(backend=backend):
                _, frame, background = self.exchange(req, backend, device, (1440, 2560))
                pixels = grayscale("h264", frame)
                self.assertEqual(len(pixels), 1440 * 2560)
                self.assertGreater(min(pixels[0], pixels[-1]), 220)
                self.assertEqual(unpack_from(">HH", background, background.index(b"\xff\xc0") + 5), (640, 360))

    def test_single_delayed_keyframe(self):
        # The stream advertises reordering, but there is no second frame.
        for op in (H264, HEVC):
            key = fixture(op, "720x960", bframes=3)[0]
            for backend, device in [("software", "-")] + ([("intel", DEVICE)] if DEVICE else []):
                for capture, width, height in ((STILL, 480, 640), (BACKGROUND, 320, 180)):
                    with self.subTest(backend=backend, op=op, capture=capture):
                        replies = self.exchange([message(op, key), message(capture)], backend, device)
                        raw = grayscale("mjpeg", replies[1])
                        self.assertEqual(len(raw), width * height)
                        self.assertGreater(raw[(height // 2) * width + width // 2], 220)

    def test_reordered_background(self):
        # Only the final picture in display order is white. A live snapshot
        # must leave the prediction chain intact for the remaining packets.
        for op in (H264, HEVC):
            clip = fixture(op, "320x180", "black", count=8, bframes=3,
                           filters=",drawbox=color=white:t=fill:enable='eq(n,7)'")
            req = [message(op, clip[0]), message(SNAPSHOT)]
            req += [message(op, frame) for frame in clip[1:]]
            req += [message(TICK), message(BACKGROUND)]
            for backend, device in [("software", "-")] + ([("intel", DEVICE)] if DEVICE else []):
                with self.subTest(backend=backend, op=op):
                    replies = self.exchange(req, backend, device)
                    raw = grayscale("mjpeg", replies[-1])
                    self.assertEqual(len(raw), 320 * 180)
                    self.assertGreater(raw[90 * 320 + 160], 220)

    def test_background(self):
        # Exercise both the scaled video surface and a new picture delivered
        # after the last tick. Neither JPEG operation may advance the video.
        for backend, device in [("software", "-")] + ([("intel", DEVICE)] if DEVICE else []):
            for profile, size in [((320, 180), (320, 180)), ((1280, 720), (640, 360)),
                                  ((720, 1280), (360, 640)), ((960, 640), (640, 426))]:
                with self.subTest(backend=backend, profile=profile):
                    requests = [
                        message(BACKGROUND), message(H264, fixture(H264, "640x360", "red")[0]),
                        message(TICK), message(SNAPSHOT), message(BACKGROUND), message(SNAPSHOT),
                        message(H264, fixture(H264, "640x360", "blue")[0]), message(BACKGROUND),
                        message(TICK),
                    ]
                    replies = self.exchange(requests, backend, device, profile)
                    self.assertEqual(replies[0], b"")
                    for i, (width, height) in [(3, (480, 270)), (4, size), (5, (480, 270)), (7, size)]:
                        jpg = replies[i]
                        # FFmpeg MJPEG uses the baseline JPEG SOF0 header.
                        self.assertEqual(unpack_from(">HH", jpg, jpg.index(b"\xff\xc0") + 5),
                                         (height, width))
                        rgb = ffmpeg("-f", "mjpeg", "-i", "pipe:0", "-pix_fmt", "rgb24",
                                     "-f", "rawvideo", data=jpg)
                        pos = 3 * (width * (height // 2) + width // 2)
                        self.assertGreater(rgb[pos + (2 if i == 7 else 0)], 200)
                    raw = grayscale("h264", replies[2] + replies[8])
                    self.assertEqual(len(raw), 2 * profile[0] * profile[1])

    def test_transcode(self):
        for op in (JPEG, PNG, H264, HEVC):
            requests = [message(TICK), message(SNAPSHOT)]
            for frame in fixture(op, "320x240", count=1 if op in (JPEG, PNG) else 4):
                requests.append(message(op, frame))
            requests += [message(TICK)] * 7 + [message(SNAPSHOT)]
            requests += [message(op, fixture(op, "640x360", "black")[0])]
            requests += [message(TICK)] * 5 + [message(SNAPSHOT)]
            for backend, device in [("software", "-")] + ([("intel", DEVICE)] if DEVICE else []):
                with self.subTest(backend=backend, op=op):
                    replies = self.exchange(requests, backend, device)
                    self.assertEqual(replies[:2], [b"", b""])
                    video = [reply for request, reply in zip(requests, replies)
                             if request[0] == TICK][1:]
                    self.assertEqual(len(video), 12)
                    for i, frame in enumerate(video):
                        nals = [nal[0] & 31 for nal in re.split(b"\x00\x00\x00?\x01", frame) if nal]
                        if i % 10 == 0:
                            self.assertTrue({5, 7, 8}.issubset(nals), nals)
                        else:
                            self.assertIn(1, nals)
                    raw = grayscale("h264", b"".join(video))
                    self.assertEqual(len(raw), 320 * 180 * 12)
                    for i in range(12):
                        row = raw[(i * 180 + 90) * 320:][:320]
                        self.assertLess(row[10], 30)
                        if i < 7:
                            self.assertGreater(row[160], 220)
                            self.assertLess(row[300], 30)
                        else:
                            self.assertLess(row[160], 30)
                    jpg = grayscale("mjpeg", replies[-8])
                    self.assertEqual(len(jpg), 480 * 270)
                    self.assertGreater(jpg[135 * 480 + 240], 220)
                    self.assertLess(jpg[135 * 480 + 10], 30)
                    after = grayscale("mjpeg", replies[-1])
                    self.assertEqual(len(after), 480 * 270)
                    self.assertLess(after[135 * 480 + 240], 30)


if __name__ == "__main__":
    unittest.main()
