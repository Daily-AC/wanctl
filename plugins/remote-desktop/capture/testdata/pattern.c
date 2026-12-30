// Rebuild loop.ivf with libvpx (BSD). This generator is never linked into Go.
// cc pattern.c $(pkg-config --cflags --libs vpx) -lm && ./a.out > loop.ivf
#include <math.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <vpx/vp8cx.h>
#include <vpx/vpx_encoder.h>

enum { width = 640, height = 400, fps = 16, frames = 2 * fps };
static void little(uint64_t value, int bytes) {
    while (bytes--) { putchar(value & 255); value >>= 8; }
}

// A moving registration target and a time ruler make stalled video visible.
// The geometry and pixel values are generated locally, without screen capture.
static void draw(vpx_image_t *image, int frame) {
    double angle = 6.28318530718 * frame / frames;
    for (int i = 0; i < 3; ++i) {
        int step = i ? 2 : 1;
        for (int y = 0; y < height; y += step) {
            unsigned char *row = image->planes[i] + (y/step) * image->stride[i];
            for (int x = 0; x < width; x += step) {
                double dx = x - width/2, dy = y - height/2;
                double radius = hypot(dx, dy);
                double cursor = hypot(dx - 104 * cos(angle), dy - 104 * sin(angle));
                int ink = radius < 5 || cursor < 14 ||
                    (fabs(radius-104) < 1.6) ||
                    (fabs(radius-130) < 4 && (fabs(dx) < 2 || fabs(dy) < 2));
                int tick = y >= 362 && y < 368 && x >= 64 && x < 576 && (x-64)%16 < 12;
                int shade = ink || (tick && (x-64)/16 <= frame) ? 235 :
                    tick || fabs(radius-64) < 1 || fabs(radius-144) < 1 ? 144 : 56;
                row[x/step] = i == 0 ? shade : i == 1 ? 128 + (235-shade)/3 : 128 - (235-shade)/5;
            }
        }
    }
}

int main(void) {
    vpx_codec_ctx_t codec;
    vpx_codec_enc_cfg_t config;
    if (vpx_codec_enc_config_default(vpx_codec_vp8_cx(), &config, 0)) return 1;
    config.g_w = width; config.g_h = height;
    config.g_timebase = (vpx_rational_t){1,fps};
    config.g_lag_in_frames = 0;
    config.kf_max_dist = fps;
    config.rc_target_bitrate = 400;
    if (vpx_codec_enc_init(&codec, vpx_codec_vp8_cx(), &config, 0)) return 1;
    vpx_image_t *image = vpx_img_alloc(NULL, VPX_IMG_FMT_I420, width, height, 1);
    if (!image) return 1;
    fputs("DKIF", stdout); little(0,2); little(32,2); fputs("VP80",stdout);
    little(width,2); little(height,2); little(fps,4); little(1,4); little(frames,4); little(0,4);
    for (int f = 0; f < frames; ++f) {
        draw(image, f);
        if (vpx_codec_encode(&codec, image, f, 1, 0, VPX_DL_GOOD_QUALITY)) return 1;
        vpx_codec_iter_t it = NULL;
        const vpx_codec_cx_pkt_t *packet;
        while ((packet = vpx_codec_get_cx_data(&codec, &it))) {
            if (packet->kind != VPX_CODEC_CX_FRAME_PKT) continue;
            little(packet->data.frame.sz,4); little(f,8);
            fwrite(packet->data.frame.buf, 1, packet->data.frame.sz, stdout);
        }
    }
    vpx_img_free(image);
    return vpx_codec_destroy(&codec) || ferror(stdout);
}
