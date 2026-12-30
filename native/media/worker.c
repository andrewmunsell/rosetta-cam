// Private, synchronous media protocol. Each request gets one bounded reply.
// Decoder and encoder lifetimes are independent of the proxy's RTP clock.
#define _POSIX_C_SOURCE 200809L
#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include <libavcodec/avcodec.h>
#include <libavutil/hwcontext.h>
#include <libavutil/intreadwrite.h>
#include <libavutil/opt.h>
#include "scale.h"

enum { JPEG = 1, H264, HEVC, TICK, SNAPSHOT, PNG, BACKGROUND, IDR_TICK, CONFIGURE, STILL };
enum { MAX_PACKET = 8 << 20, BACKGROUND_EDGE = 640, MAX_FPS = 60 };

typedef struct {
    int width, height, fps, kbps;
    int64_t pts;
    AVBufferRef *device;
    AVCodecContext *decoder, *encoder, *mjpeg;
    AVPacket *packet;
    AVFrame *incoming, *latest, *surface, *thumbnail;
    Scaler video, snapshot;
} Worker;

static void release(Worker *w)
{
    av_packet_free(&w->packet);
    av_frame_free(&w->incoming);
    av_frame_free(&w->latest);
    av_frame_free(&w->surface);
    av_frame_free(&w->thumbnail);
    avcodec_free_context(&w->encoder);
    avcodec_free_context(&w->mjpeg);
    avcodec_free_context(&w->decoder);
    scaler_free(&w->video);
    scaler_free(&w->snapshot);
    av_buffer_unref(&w->device);
}

static enum AVPixelFormat select_vaapi(AVCodecContext *ctx, const enum AVPixelFormat *formats)
{
    (void)ctx;
    for (; *formats != AV_PIX_FMT_NONE; formats++)
        if (*formats == AV_PIX_FMT_VAAPI)
            return *formats;
    return AV_PIX_FMT_NONE;
}

static int decode(Worker *w, enum AVCodecID id, AVPacket *packet)
{
    int hardware = w->device && (id == AV_CODEC_ID_H264 || id == AV_CODEC_ID_HEVC);
    if (!w->decoder || w->decoder->codec_id != id) {
        avcodec_free_context(&w->decoder);
        av_frame_unref(w->latest);
        av_frame_unref(w->surface);
        const AVCodec *codec = avcodec_find_decoder(id);
        if (!codec)
            return AVERROR_DECODER_NOT_FOUND;
        AVCodecContext *ctx = w->decoder = avcodec_alloc_context3(codec);
        if (!ctx)
            return AVERROR(ENOMEM);
        ctx->thread_count = 1;
        ctx->max_pixels = 4096 * 2304;
        ctx->err_recognition = AV_EF_EXPLODE;
        if (hardware) {
            ctx->get_format = select_vaapi;
            ctx->hw_device_ctx = av_buffer_ref(w->device);
            if (!ctx->hw_device_ctx)
                return AVERROR(ENOMEM);
        }
        int ret = avcodec_open2(ctx, codec, NULL);
        if (ret < 0)
            return ret;
    }

    // Each status PNG is a complete image. Without the key flag libavcodec
    // can add the new pixels to the previous image as a PNG delta frame.
    if (packet && id == AV_CODEC_ID_PNG)
        packet->flags |= AV_PKT_FLAG_KEY;
    int ret = avcodec_send_packet(w->decoder, packet);
    if (ret < 0)
        return ret;
    while ((ret = avcodec_receive_frame(w->decoder, w->incoming)) >= 0) {
        AVFrame *f = w->incoming;
        if (f->width <= 0 || f->height <= 0 || f->width > 4096 || f->height > 4096 ||
            (f->flags & AV_FRAME_FLAG_CORRUPT) || f->decode_error_flags ||
            (hardware && f->format != AV_PIX_FMT_VAAPI))
            return AVERROR_INVALIDDATA;
        // Skip VPP on pictures superseded before the next output tick.
        av_frame_unref(w->surface);
        av_frame_unref(w->latest);
        av_frame_move_ref(w->latest, f);
    }
    return ret == AVERROR(EAGAIN) || (!packet && ret == AVERROR_EOF) ? 0 : ret;
}

static int init_encoder(Worker *w, AVFrame *f, int snapshot)
{
    const char *name = snapshot ? "mjpeg" : (w->device ? "h264_vaapi" : "libx264");
    const AVCodec *codec = avcodec_find_encoder_by_name(name);
    if (!codec)
        return AVERROR_ENCODER_NOT_FOUND;
    AVCodecContext *ctx = avcodec_alloc_context3(codec);
    if (!ctx)
        return AVERROR(ENOMEM);
    if (snapshot)
        w->mjpeg = ctx;
    else
        w->encoder = ctx;

    ctx->width = f->width;
    ctx->height = f->height;
    ctx->pix_fmt = f->format;
    ctx->sample_aspect_ratio = (AVRational){1, 1};
    ctx->time_base = (AVRational){1, w->fps};
    ctx->framerate = (AVRational){w->fps, 1};
    ctx->thread_count = 1;
    if (snapshot) {
        ctx->color_range = AVCOL_RANGE_JPEG;
        ctx->flags |= AV_CODEC_FLAG_QSCALE;
        ctx->global_quality = FF_QP2LAMBDA * 3;
    } else {
        ctx->gop_size = w->fps;
        ctx->max_b_frames = 0;
        ctx->bit_rate = ctx->rc_max_rate = ctx->rc_buffer_size = w->kbps * 1000;
        ctx->flags |= AV_CODEC_FLAG_LOW_DELAY;
        if (w->device) {
            if (!f->hw_frames_ctx || f->format != AV_PIX_FMT_VAAPI)
                return AVERROR_INVALIDDATA;
            ctx->hw_frames_ctx = av_buffer_ref(f->hw_frames_ctx);
            if (!ctx->hw_frames_ctx)
                return AVERROR(ENOMEM);
            if (av_opt_set(ctx->priv_data, "profile", "constrained_baseline", 0) < 0 ||
                av_opt_set(ctx->priv_data, "coder", "cavlc", 0) < 0 ||
                av_opt_set_int(ctx->priv_data, "async_depth", 1, 0) < 0 ||
                av_opt_set_int(ctx->priv_data, "aud", 1, 0) < 0)
                return AVERROR_OPTION_NOT_FOUND;
        } else {
            if (av_opt_set(ctx->priv_data, "preset", "veryfast", 0) < 0 ||
                av_opt_set(ctx->priv_data, "profile", "baseline", 0) < 0 ||
                av_opt_set(ctx->priv_data, "tune", "zerolatency", 0) < 0 ||
                av_opt_set_int(ctx->priv_data, "forced-idr", 1, 0) < 0 ||
                av_opt_set(ctx->priv_data, "x264-params", "aud=1:repeat-headers=1:scenecut=0", 0) < 0)
                return AVERROR_OPTION_NOT_FOUND;
        }
    }
    return avcodec_open2(ctx, codec, NULL);
}

static int encode(Worker *w, unsigned op)
{
    // Final captures have no following packets to release reordered pictures.
    // A live SNAPSHOT must leave the decoder's prediction chain intact.
    if (w->decoder && (op == STILL || (op == BACKGROUND && w->decoder->has_b_frames))) {
        int ret = decode(w, w->decoder->codec_id, NULL);
        if (ret < 0)
            return ret;
    }
    if (!w->latest->buf[0])
        return 0;
    int snapshot = op == SNAPSHOT || op == BACKGROUND || op == STILL;
    AVFrame *f = snapshot ? w->thumbnail : w->surface;
    int ret = 0;
    if (snapshot) {
        int width = 480, height = 270;
        AVFrame *source = w->latest;
        if (op == BACKGROUND || op == STILL) {
            // Keep the source shape for a still shared across profiles.
            int x = op == STILL ? source->width : w->width;
            int y = op == STILL ? source->height : w->height;
            int limit = FFMAX(BACKGROUND_EDGE, FFMAX(x, y));
            width = FFMAX(2, 2 * av_rescale(x, BACKGROUND_EDGE / 2, limit));
            height = FFMAX(2, 2 * av_rescale(y, BACKGROUND_EDGE / 2, limit));
            // decode() invalidates the scaled surface on every new picture.
            // A final frame can arrive after the last tick, so fall back to
            // scaling it directly without touching the video encoder.
            if (op == BACKGROUND && w->surface->buf[0])
                source = w->surface;
        }
        av_frame_unref(f);
        ret = scale_snapshot(&w->snapshot, source, f, width, height);
        if (w->mjpeg && (w->mjpeg->width != width || w->mjpeg->height != height))
            avcodec_free_context(&w->mjpeg);
    } else if (!f->buf[0]) {
        ret = scale_video(&w->video, w->latest, f, w->device, w->width, w->height);
    }
    if (ret < 0)
        return ret;
    if (!(snapshot ? w->mjpeg : w->encoder)) {
        ret = init_encoder(w, f, snapshot);
        if (ret < 0)
            return ret;
    }

    AVCodecContext *enc = snapshot ? w->mjpeg : w->encoder;
    f->pts = snapshot ? enc->frame_num : w->pts++;
    f->sample_aspect_ratio = (AVRational){1, 1};
    // A sparse live stream may take many seconds to fill a frame-count GOP.
    // Let the media clock request a random access point on the next picture.
    f->pict_type = op == IDR_TICK ? AV_PICTURE_TYPE_I : AV_PICTURE_TYPE_NONE;
    f->flags &= ~AV_FRAME_FLAG_KEY;
    ret = avcodec_send_frame(enc, f);
    if (ret < 0)
        return ret;
    // Each output tick must produce a whole access unit immediately.
    return avcodec_receive_packet(enc, w->packet);
}

static int valid_dimensions(int width, int height)
{
    return width >= 16 && height >= 16 && !(width % 2) && !(height % 2) &&
           FFMAX(width, height) <= 3840 && FFMIN(width, height) <= 2160;
}

// The encoder is low delay, with one complete reply per tick. Preserve the
// decoder, its prediction chain and the latest unscaled picture throughout.
static int configure(Worker *w, unsigned size)
{
    uint8_t data[5];
    if (size != sizeof(data) || fread(data, 1, size, stdin) != size)
        return AVERROR_INVALIDDATA;
    int fps = data[0], width = AV_RB16(data + 1), height = AV_RB16(data + 3);
    if (fps < 1 || fps > MAX_FPS || !valid_dimensions(width, height))
        return AVERROR_INVALIDDATA;
    if (w->fps == fps && w->width == width && w->height == height)
        return 0;
    avcodec_free_context(&w->encoder);
    if (w->width != width || w->height != height) {
        av_frame_unref(w->surface);
        scaler_free(&w->video);
        w->video = (Scaler){0};
    }
    w->fps = fps;
    w->width = width;
    w->height = height;
    w->pts = 0;
    return 0;
}

static int run(Worker *w)
{
    static const enum AVCodecID codecs[STILL + 1] = {
        [JPEG] = AV_CODEC_ID_MJPEG, [H264] = AV_CODEC_ID_H264,
        [HEVC] = AV_CODEC_ID_HEVC, [PNG] = AV_CODEC_ID_PNG
    };
    uint8_t header[5];
    for (;;) {
        size_t count = fread(header, 1, sizeof(header), stdin);
        if (!count && feof(stdin))
            return 0;
        if (count != sizeof(header))
            return AVERROR_INVALIDDATA;
        unsigned op = header[0], size = AV_RB32(header + 1);
        if (op < JPEG || op > STILL || size > MAX_PACKET ||
            ((codecs[op] != AV_CODEC_ID_NONE || op == CONFIGURE) != (size > 0)))
            return AVERROR_INVALIDDATA;
        int ret;
        if (op == CONFIGURE) {
            ret = configure(w, size);
        } else if (size) {
            ret = av_new_packet(w->packet, (int)size);
            if (ret < 0)
                return ret;
            if (fread(w->packet->data, 1, size, stdin) != size)
                return AVERROR_INVALIDDATA;
            ret = decode(w, codecs[op], w->packet);
            av_packet_unref(w->packet);
        } else {
            ret = encode(w, op);
            // Snapshot support is optional. A failed readback must not tear
            // down a working live encoder or invalidate its reference frames.
            if (ret < 0 && (op == SNAPSHOT || op == BACKGROUND)) {
                av_packet_unref(w->packet);
                av_frame_unref(w->thumbnail);
                avcodec_free_context(&w->mjpeg);
                scaler_free(&w->snapshot);
                w->snapshot = (Scaler){0};
                ret = 0;
            }
        }
        if (ret < 0)
            return ret;

        if (w->packet->size < 0 || w->packet->size > MAX_PACKET)
            return AVERROR_INVALIDDATA;
        size_t length = (size_t)w->packet->size;
        AV_WB32(header, length);
        if (fwrite(header, 1, 4, stdout) != 4 ||
            (length && fwrite(w->packet->data, 1, length, stdout) != length) ||
            fflush(stdout) != 0)
            return AVERROR(EIO);
        av_packet_unref(w->packet);
    }
}

static int number(const char *text, int min, int max)
{
    char *end;
    long n = strtol(text, &end, 10);
    return *end || n < min || n > max ? 0 : (int)n;
}

int main(int argc, char **argv)
{
    av_log_set_level(AV_LOG_QUIET);
    Worker w = {0};
    if (argc != 7 || !valid_dimensions(w.width = number(argv[1], 16, 3840),
                                       w.height = number(argv[2], 16, 3840)) ||
        !(w.fps = number(argv[3], 1, MAX_FPS)) || !(w.kbps = number(argv[4], 64, 50000)) ||
        (strcmp(argv[5], "software") && strcmp(argv[5], "intel"))) {
        fputs("invalid media configuration\n", stderr);
        return 2;
    }

    if (!strcmp(argv[5], "intel")) {
        if (setenv("LIBVA_DRIVER_NAME", "iHD", 1) ||
            av_hwdevice_ctx_create(&w.device, AV_HWDEVICE_TYPE_VAAPI, argv[6], NULL, 0) < 0) {
            fputs("Intel VA-API device initialization failed\n", stderr);
            return 1;
        }
    }
    w.packet = av_packet_alloc();
    w.incoming = av_frame_alloc();
    w.latest = av_frame_alloc();
    w.surface = av_frame_alloc();
    w.thumbnail = av_frame_alloc();
    int ret = (!w.packet || !w.incoming || !w.latest || !w.surface || !w.thumbnail)
        ? AVERROR(ENOMEM) : run(&w);
    release(&w);
    if (ret < 0) {
        fprintf(stderr, "media processing failed (%d)\n", ret);
        return 1;
    }
    return 0;
}
