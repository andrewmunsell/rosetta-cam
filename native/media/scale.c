#include <errno.h>
#include <stdio.h>
#include <libavfilter/buffersink.h>
#include <libavfilter/buffersrc.h>
#include <libavutil/hwcontext.h>
#include <libavutil/imgutils.h>
#include "scale.h"

void scaler_free(Scaler *s)
{
    sws_freeContext(s->software);
    avfilter_graph_free(&s->graph);
    av_buffer_unref(&s->upload_pool);
}

// Fit a picture into a square-pixel output, keeping 4:2:0 offsets aligned.
static void fit(const AVFrame *input, int width, int height, int *fw, int *fh)
{
    AVRational sar = input->sample_aspect_ratio;
    if (sar.num <= 0 || sar.den <= 0)
        sar = (AVRational){1, 1};
    int64_t x = (int64_t)input->width * sar.num;
    int64_t y = (int64_t)input->height * sar.den;
    *fw = width;
    *fh = height;
    if (x * height > y * width)
        *fh = FFMAX(2, av_rescale(width, y, x) & ~1LL);
    else
        *fw = FFMAX(2, av_rescale(height, x, y) & ~1LL);
}

static int software_scale(Scaler *s, AVFrame *in, AVFrame *out, int width, int height,
                          enum AVPixelFormat format)
{
    int w, h;
    fit(in, width, height, &w, &h);
    // A matching software video frame needs only a new header for the
    // encoder's timestamps and flags. Keep decoder metadata out of the feed.
    if (format == AV_PIX_FMT_YUV420P && in->format == format &&
        (in->color_range == AVCOL_RANGE_MPEG || in->color_range == AVCOL_RANGE_UNSPECIFIED) &&
        in->width == width && in->height == height && w == width && h == height) {
        int ret = av_frame_ref(out, in);
        if (ret < 0)
            return ret;
        av_frame_side_data_free(&out->side_data, &out->nb_side_data);
        av_dict_free(&out->metadata);
        out->color_range = AVCOL_RANGE_MPEG;
        return 0;
    }
    int x = ((width - w) / 2) & ~1;
    int y = ((height - h) / 2) & ~1;
    out->width = width;
    out->height = height;
    out->format = format;
    out->color_range = format == AV_PIX_FMT_YUVJ420P ? AVCOL_RANGE_JPEG : AVCOL_RANGE_MPEG;
    int ret = av_frame_get_buffer(out, 32);
    if (ret < 0)
        return ret;
    if (w != width || h != height) {
        ptrdiff_t strides[4] = {out->linesize[0], out->linesize[1], out->linesize[2], 0};
        ret = av_image_fill_black(out->data, strides, format, out->color_range, width, height);
        if (ret < 0)
            return ret;
    }
    uint8_t *planes[4] = {
        out->data[0] + y * out->linesize[0] + x,
        out->data[1] + (y / 2) * out->linesize[1] + (format == AV_PIX_FMT_NV12 ? x : x / 2),
        out->data[2] ? out->data[2] + (y / 2) * out->linesize[2] + x / 2 : NULL,
        NULL
    };
    s->software = sws_getCachedContext(s->software, in->width, in->height, in->format,
                                       w, h, format, SWS_BILINEAR, NULL, NULL, NULL);
    if (!s->software)
        return AVERROR(EINVAL);
    ret = sws_scale(s->software, (const uint8_t *const *)in->data, in->linesize,
                    0, in->height, planes, out->linesize);
    return ret == h ? 0 : AVERROR_INVALIDDATA;
}

static int scale_vaapi(Scaler *s, AVFrame *in, AVFrame *out, int width, int height);

int scale_snapshot(Scaler *s, AVFrame *input, AVFrame *output, int width, int height)
{
    if (!input->hw_frames_ctx)
        return software_scale(s, input, output, width, height, AV_PIX_FMT_YUVJ420P);
    // Do any downscaling on the GPU before downloading the preview.
    AVFrame *preview = NULL;
    AVFrame *download = av_frame_alloc();
    if (!download)
        return AVERROR(ENOMEM);
    int ret = 0;
    if (input->width != width || input->height != height ||
        (input->sample_aspect_ratio.num > 0 &&
         input->sample_aspect_ratio.num != input->sample_aspect_ratio.den)) {
        preview = av_frame_alloc();
        ret = preview ? scale_vaapi(s, input, preview, width, height) : AVERROR(ENOMEM);
    }
    if (ret >= 0)
        ret = av_hwframe_transfer_data(download, preview ? preview : input, 0);
    if (ret >= 0)
        ret = software_scale(s, download, output, width, height, AV_PIX_FMT_YUVJ420P);
    av_frame_free(&preview);
    av_frame_free(&download);
    return ret;
}

int scale_video(Scaler *s, AVFrame *input, AVFrame *output, AVBufferRef *device,
                int width, int height)
{
    if (!device)
        return software_scale(s, input, output, width, height, AV_PIX_FMT_YUV420P);
    if (input->hw_frames_ctx)
        return scale_vaapi(s, input, output, width, height);

    // The JPEG simulator and synthetic slates are software inputs.
    if (!s->upload_pool) {
        s->upload_pool = av_hwframe_ctx_alloc(device);
        if (!s->upload_pool)
            return AVERROR(ENOMEM);
        AVHWFramesContext *ctx = (AVHWFramesContext *)s->upload_pool->data;
        ctx->format = AV_PIX_FMT_VAAPI;
        ctx->sw_format = AV_PIX_FMT_NV12;
        ctx->width = width;
        ctx->height = height;
        int ret = av_hwframe_ctx_init(s->upload_pool);
        if (ret < 0)
            return ret;
    }
    AVFrame *upload = av_frame_alloc();
    if (!upload)
        return AVERROR(ENOMEM);
    int ret = software_scale(s, input, upload, width, height, AV_PIX_FMT_NV12);
    if (ret >= 0)
        ret = av_hwframe_get_buffer(s->upload_pool, output, 0);
    if (ret >= 0)
        ret = av_hwframe_transfer_data(output, upload, 0);
    av_frame_free(&upload);
    return ret;
}


// Hardware graphs accept only frames belonging to the current decoder pool.
// Explicit links and disabled auto-conversion prevent implicit CPU transfers.
static int append(AVFilterGraph *graph, AVFilterContext **tail, const char *name,
                  const char *args)
{
    const AVFilter *filter = avfilter_get_by_name(name);
    if (!filter)
        return AVERROR_FILTER_NOT_FOUND;
    AVFilterContext *node;
    int ret = avfilter_graph_create_filter(&node, filter, name, args, NULL, graph);
    if (ret < 0)
        return ret;
    ret = avfilter_link(*tail, 0, node, 0);
    if (ret >= 0)
        *tail = node;
    return ret;
}

static int configure_graph(Scaler *s, const AVFrame *input, int width, int height,
                           int w, int h)
{
    avfilter_graph_free(&s->graph);
    s->graph = avfilter_graph_alloc();
    if (!s->graph)
        return AVERROR(ENOMEM);
    s->graph->nb_threads = 1;
    avfilter_graph_set_auto_convert(s->graph, AVFILTER_AUTO_CONVERT_NONE);
    const AVFilter *buffer = avfilter_get_by_name("buffer");
    if (!buffer)
        return AVERROR_FILTER_NOT_FOUND;
    s->src = avfilter_graph_alloc_filter(s->graph, buffer, "decoder");
    AVBufferSrcParameters *params = av_buffersrc_parameters_alloc();
    if (!params || !s->src) {
        av_free(params);
        return AVERROR(ENOMEM);
    }
    params->width = input->width;
    params->height = input->height;
    params->time_base = (AVRational){1, 90000};
    params->sample_aspect_ratio = (AVRational){1, 1};
    params->format = AV_PIX_FMT_VAAPI;
    params->hw_frames_ctx = input->hw_frames_ctx;
    params->color_space = input->colorspace;
    params->color_range = input->color_range;
    int ret = av_buffersrc_parameters_set(s->src, params);
    av_free(params);
    if (ret < 0)
        return ret;
    ret = avfilter_init_str(s->src, NULL);
    if (ret < 0)
        return ret;

    AVFilterContext *tail = s->src;
    char args[80];
    snprintf(args, sizeof(args), "w=%d:h=%d:format=nv12", w, h);
    ret = append(s->graph, &tail, "scale_vaapi", args);
    if (ret < 0)
        return ret;
    if (w != width || h != height) {
        snprintf(args, sizeof(args), "w=%d:h=%d:x=%d:y=%d", width, height,
                 ((width - w) / 2) & ~1, ((height - h) / 2) & ~1);
        ret = append(s->graph, &tail, "pad_vaapi", args);
        if (ret < 0)
            return ret;
    }
    ret = append(s->graph, &tail, "buffersink", NULL);
    if (ret < 0)
        return ret;
    s->sink = tail;
    s->pool = input->hw_frames_ctx->data;
    s->width = input->width;
    s->height = input->height;
    s->fit_width = w;
    s->fit_height = h;
    s->output_width = width;
    s->output_height = height;
    return avfilter_graph_config(s->graph, NULL);
}

static int scale_vaapi(Scaler *s, AVFrame *in, AVFrame *out, int width, int height)
{
    int w, h;
    fit(in, width, height, &w, &h);
    if (!s->graph || s->pool != in->hw_frames_ctx->data || in->width != s->width ||
        in->height != s->height || s->fit_width != w || s->fit_height != h ||
        s->output_width != width || s->output_height != height) {
        int ret = configure_graph(s, in, width, height, w, h);
        if (ret < 0)
            return ret;
    }
    int ret = av_buffersrc_write_frame(s->src, in);
    if (ret < 0)
        return ret;
    ret = av_buffersink_get_frame(s->sink, out);
    if (ret < 0)
        return ret;
    if (!out->hw_frames_ctx || out->format != AV_PIX_FMT_VAAPI ||
        out->width != width || out->height != height)
        return AVERROR_INVALIDDATA;
    return 0;
}
