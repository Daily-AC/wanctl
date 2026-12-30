//go:build darwin && cgo

#import <Foundation/Foundation.h>
#import <ScreenCaptureKit/ScreenCaptureKit.h>
#import <VideoToolbox/VideoToolbox.h>
#import "video_darwin.h"

struct Encoder {
    VTCompressionSessionRef vt;
    int width, height;
    int64_t pts;
    CMSampleBufferRef sample;
    NSMutableData *annex;
};

// Only one frame can be pending. CompleteFrames joins the callback before
// the sample is read, even when VT runs the encoder on a different thread.
static void encoded(void *ctx, void *ref, OSStatus status, VTEncodeInfoFlags flags,
                    CMSampleBufferRef sample) {
    Encoder *e = ctx;
    if (!status && sample && !(flags & kVTEncodeInfo_FrameDropped))
        e->sample = (CMSampleBufferRef)CFRetain(sample);
}

bool encoder_hardware(Encoder *e) {
    CFTypeRef used = NULL;
    OSStatus status = VTSessionCopyProperty(e->vt,
        kVTCompressionPropertyKey_UsingHardwareAcceleratedVideoEncoder, NULL, &used);
    bool hardware = !status && used == kCFBooleanTrue;
    if (used) CFRelease(used);
    return hardware;
}

void encoder_close(Encoder *e) {
    if (e->vt) {
        VTCompressionSessionInvalidate(e->vt);
        CFRelease(e->vt);
    }
    if (e->sample) CFRelease(e->sample);
    [e->annex release];
    free(e);
}

Encoder *encoder_create(int w, int h) {
    @autoreleasepool {
        Encoder *e = calloc(1, sizeof(*e));
        if (!e) return NULL;
        e->width = w;
        e->height = h;
        e->annex = [[NSMutableData alloc] init];
        NSDictionary *spec = @{
            (id)kVTVideoEncoderSpecification_EnableHardwareAcceleratedVideoEncoder: @YES
        };
        NSDictionary *attrs = @{
            (id)kCVPixelBufferPixelFormatTypeKey: @(kCVPixelFormatType_32BGRA),
            (id)kCVPixelBufferIOSurfacePropertiesKey: @{}
        };
        NSDictionary *props = @{
            (id)kVTCompressionPropertyKey_RealTime: @YES,
            (id)kVTCompressionPropertyKey_ProfileLevel: (id)kVTProfileLevel_H264_Baseline_AutoLevel,
            (id)kVTCompressionPropertyKey_AllowFrameReordering: @NO,
            (id)kVTCompressionPropertyKey_ExpectedFrameRate: @20,
            (id)kVTCompressionPropertyKey_MaxKeyFrameInterval: @60,
            (id)kVTCompressionPropertyKey_AverageBitRate: @2500000
        };
        if (VTCompressionSessionCreate(NULL,w,h,kCMVideoCodecType_H264,
                    (CFDictionaryRef)spec,(CFDictionaryRef)attrs,NULL,encoded,e,&e->vt) ||
            VTSessionSetProperties(e->vt, (CFDictionaryRef)props) ||
            VTCompressionSessionPrepareToEncodeFrames(e->vt)) {
            encoder_close(e);
            return NULL;
        }
        return e;
    }
}

static bool encode(Encoder *e, CVPixelBufferRef pixels, bool force) {
    if (e->sample) { CFRelease(e->sample); e->sample = NULL; }
    NSDictionary *opts = force ? @{(id)kVTEncodeFrameOptionKey_ForceKeyFrame: @YES} : nil;
    if (VTCompressionSessionEncodeFrame(e->vt,pixels,CMTimeMake(e->pts++,20),
            CMTimeMake(1,20),(CFDictionaryRef)opts,NULL,NULL) ||
        VTCompressionSessionCompleteFrames(e->vt,kCMTimeInvalid) || !e->sample) return false;
    CMBlockBufferRef data = CMSampleBufferGetDataBuffer(e->sample);
    CMFormatDescriptionRef desc = CMSampleBufferGetFormatDescription(e->sample);
    if (!data || !desc) return false;
    size_t n = CMBlockBufferGetDataLength(data), count;
    int prefix;
    if (!n || n > (8<<20) || CMVideoFormatDescriptionGetH264ParameterSetAtIndex(
            desc,0,NULL,NULL,&count,&prefix) || prefix < 1 || prefix > 4 || count < 2) return false;
    [e->annex setLength:0];
    bool idr = false;
    for (size_t off=0; off<n;) {
        uint32_t len = 0;
        if (CMBlockBufferCopyDataBytes(data,off,prefix,((uint8_t *)&len)+4-prefix)) return false;
        off += prefix;
        len = CFSwapInt32BigToHost(len);
        uint8_t type;
        if (!len || len > n-off || CMBlockBufferCopyDataBytes(data,off,1,&type)) return false;
        if ((type & 31) == 5 && !idr) {
            for (size_t i=0; i<count; ++i) {
                const uint8_t *set;
                size_t size;
                if (CMVideoFormatDescriptionGetH264ParameterSetAtIndex(desc,i,&set,&size,NULL,NULL)) return false;
                [e->annex appendBytes:"\0\0\0\1" length:4];
                [e->annex appendBytes:set length:size];
            }
            idr = true;
        }
        [e->annex appendBytes:"\0\0\0\1" length:4];
        NSUInteger start = e->annex.length;
        [e->annex increaseLengthBy:len];
        if (CMBlockBufferCopyDataBytes(data,off,len,(uint8_t *)e->annex.mutableBytes+start)) return false;
        off += len;
    }
    return !force || idr;
}

bool encode_bgra(Encoder *e, void *src, bool force) {
    @autoreleasepool {
        CVPixelBufferRef buf = NULL;
        CVPixelBufferPoolRef pool = VTCompressionSessionGetPixelBufferPool(e->vt);
        if (!pool || CVPixelBufferPoolCreatePixelBuffer(NULL,pool,&buf)) return false;
        if (CVPixelBufferLockBaseAddress(buf,0)) { CFRelease(buf); return false; }
        size_t stride = CVPixelBufferGetBytesPerRow(buf);
        for (int i=0; i<e->height; i++)
            memcpy(CVPixelBufferGetBaseAddress(buf)+stride*i,src+4*i*e->width,4*e->width);
        CVPixelBufferUnlockBaseAddress(buf,0);
        bool ok = encode(e,buf,force);
        CFRelease(buf);
        return ok;
    }
}
void *output_bytes(Encoder *e) { return e->annex.mutableBytes; }
int output_length(Encoder *e) { return (int)e->annex.length; }

int screen_status(void) {
    if (@available(macOS 14.0,*)) {
        if (!CGPreflightScreenCaptureAccess()) return 0;
        CFDictionaryRef session = CGSessionCopyCurrentDictionary();
        if (!session) return -1;
        BOOL active = CFDictionaryGetValue(session,kCGSessionOnConsoleKey) == kCFBooleanTrue &&
            CFDictionaryGetValue(session,CFSTR("CGSSessionScreenIsLocked")) != kCFBooleanTrue;
        CFRelease(session);
        return active ? 1 : -1;
    }
    return -1;
}

// The completion block owns the result container and semaphore past a
// timeout. No callback can access a freed encoder or a Go buffer.
void *screen_open(int *width, int *height) {
    if (@available(macOS 14.0,*)) {
        @autoreleasepool {
            dispatch_semaphore_t sem = dispatch_semaphore_create(0);
            NSMutableArray *found = [NSMutableArray array];
            [SCShareableContent getShareableContentExcludingDesktopWindows:NO onScreenWindowsOnly:YES
                completionHandler:^(SCShareableContent *content,NSError *err) {
                    if (!err) for (SCDisplay *d in content.displays)
                        if (d.displayID == CGMainDisplayID()) [found addObject:d];
                    dispatch_semaphore_signal(sem);
                }];
            long late = dispatch_semaphore_wait(sem,dispatch_time(DISPATCH_TIME_NOW,NSEC_PER_SEC));
            dispatch_release(sem);
            if (late || !found.count) return NULL;
            SCDisplay *d = found.firstObject;
            *width = (int)d.width;
            *height = (int)d.height;
            SCContentFilter *filter = [[[SCContentFilter alloc] initWithDisplay:d excludingWindows:@[]] autorelease];
            return [[NSArray alloc] initWithObjects:d,filter,nil];
        }
    }
    return NULL;
}
void screen_close(void *screen) { [(NSArray *)screen release]; }

bool screen_frame(void *screen,Encoder *e,bool force) {
    if (@available(macOS 14.0,*)) {
        @autoreleasepool {
            NSArray *state = screen;
            SCDisplay *d = state.firstObject;
            CGRect bounds = CGDisplayBounds(CGMainDisplayID());
            if (d.displayID != CGMainDisplayID() || bounds.size.width != d.width ||
                bounds.size.height != d.height || state.count != 2) return false;
            SCStreamConfiguration *config = [[[SCStreamConfiguration alloc] init] autorelease];
            config.width = e->width;
            config.height = e->height;
            config.pixelFormat = kCVPixelFormatType_32BGRA;
            config.showsCursor = YES;
            dispatch_semaphore_t sem = dispatch_semaphore_create(0);
            NSMutableArray *frames = [NSMutableArray array];
            [SCScreenshotManager captureSampleBufferWithFilter:[state lastObject] configuration:config
                completionHandler:^(CMSampleBufferRef sample,NSError *err) {
                    if (!err && sample) [frames addObject:(id)sample];
                    dispatch_semaphore_signal(sem);
                }];
            long late = dispatch_semaphore_wait(sem,dispatch_time(DISPATCH_TIME_NOW,NSEC_PER_SEC));
            dispatch_release(sem);
            if (late || !frames.count || screen_status()!=1) return false;
            CVPixelBufferRef buf = CMSampleBufferGetImageBuffer((CMSampleBufferRef)frames.firstObject);
            return buf && encode(e,buf,force);
        }
    }
    return false;
}
