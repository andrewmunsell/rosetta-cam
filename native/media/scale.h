#pragma once

#include <libavfilter/avfilter.h>
#include <libavutil/frame.h>
#include <libswscale/swscale.h>

typedef struct {
    struct SwsContext *software;
    AVFilterGraph *graph;
    AVFilterContext *src, *sink;
    AVBufferRef *upload_pool;
    const void *pool;
    int width, height, fit_width, fit_height, output_width, output_height;
} Scaler;

void scaler_free(Scaler *s);
int scale_video(Scaler *s, AVFrame *input, AVFrame *output, AVBufferRef *device,
                int width, int height);
int scale_snapshot(Scaler *s, AVFrame *input, AVFrame *output, int width, int height);
