#import <Foundation/Foundation.h>
#import <CoreGraphics/CoreGraphics.h>
#import <ImageIO/ImageIO.h>

// Vector masters in a 100 x 100, y-down grid. The shared tile takes its dark
// charcoal and amber from OKDisk's UI; the glyphs echo MenuStatus.m's templates.
static CGColorRef color(CGColorSpaceRef space, unsigned rgb) CF_RETURNS_RETAINED {
    CGFloat rgba[] = { ((rgb >> 16) & 255) / 255.0, ((rgb >> 8) & 255) / 255.0,
                       (rgb & 255) / 255.0, 1 };
    return CGColorCreate(space, rgba);
}

static void solid(CGContextRef ctx, CGColorSpaceRef space, unsigned rgb) {
    CGColorRef c = color(space, rgb);
    CGContextSetFillColorWithColor(ctx, c);
    CGColorRelease(c);
}

static void gradient(CGContextRef ctx, CGColorSpaceRef space, CGPathRef path,
                     unsigned top, unsigned bottom, CGFloat y0, CGFloat y1) {
    CGColorRef first = color(space, top), last = color(space, bottom);
    const void *stops[] = { first, last };
    CFArrayRef colors = CFArrayCreate(NULL, stops, 2, &kCFTypeArrayCallBacks);
    CGGradientRef ramp = CGGradientCreateWithColors(space, colors, NULL);
    CGContextSaveGState(ctx);
    CGContextAddPath(ctx, path);
    CGContextClip(ctx);
    CGContextDrawLinearGradient(ctx, ramp, CGPointMake(50, y0), CGPointMake(50, y1),
                                kCGGradientDrawsBeforeStartLocation | kCGGradientDrawsAfterEndLocation);
    CGContextRestoreGState(ctx);
    CGGradientRelease(ramp);
    CFRelease(colors);
    CGColorRelease(last);
    CGColorRelease(first);
}

static CGPathRef tilePath(CGFloat scale, CGFloat dy) CF_RETURNS_RETAINED {
    CGMutablePathRef path = CGPathCreateMutable();
    // The two Béziers of each corner blend into straight sides. Rotate the
    // same top-right corner around the center to keep the tile symmetric.
    CGPathMoveToPoint(path, NULL, 63, 10);
    const CGAffineTransform turns[] = {
        { 1, 0, 0, 1, 0, 0 }, { 0, 1, -1, 0, 100, 0 },
        { -1, 0, 0, -1, 100, 100 }, { 0, -1, 1, 0, 0, 100 }
    };
    for (size_t i = 0; i < sizeof(turns) / sizeof(turns[0]); i++) {
        CGPathAddLineToPoint(path, &turns[i], 63, 10);
        CGPathAddCurveToPoint(path, &turns[i], 75.5, 10, 79.5, 12.5, 83.5, 16.5);
        CGPathAddCurveToPoint(path, &turns[i], 87.5, 20.5, 90, 24.5, 90, 37);
    }
    CGPathCloseSubpath(path);
    CGAffineTransform transform = CGAffineTransformMake(scale, 0, 0, scale,
                                                        50 * (1 - scale), 50 * (1 - scale) + dy);
    CGPathRef result = CGPathCreateCopyByTransformingPath(path, &transform);
    CGPathRelease(path);
    return result;
}

static void fill(CGContextRef ctx, CGPathRef path) {
    CGContextAddPath(ctx, path);
    CGContextFillPath(ctx);
}

static void rounded(CGContextRef ctx, CGRect rect, CGFloat radius) {
    CGPathRef path = CGPathCreateWithRoundedRect(rect, radius, radius, NULL);
    fill(ctx, path);
    CGPathRelease(path);
}

static void drawTile(CGContextRef ctx, CGColorSpaceRef space, BOOL compact) {
    CGPathRef rim = tilePath(1, 0), face = tilePath(compact ? 0.96 : 0.975, 0);
    if (!compact) {
        CGPathRef shadow = tilePath(1, 1.7);
        CGContextSetRGBFillColor(ctx, 0, 0, 0, 0.25);
        fill(ctx, shadow);
        CGPathRelease(shadow);
    }
    gradient(ctx, space, rim, 0x856c47, 0x4f4435, 10, 90);
    gradient(ctx, space, face, 0x3c3022, 0x161615, 10, 86);
    CGPathRelease(face);
    CGPathRelease(rim);
}

static void drawLaptop(CGContextRef ctx, CGColorSpaceRef space, BOOL compact) {
    CGPathRef lid = CGPathCreateWithRoundedRect(CGRectMake(25, 28, 50, 37), 5, 5, NULL);
    gradient(ctx, space, lid, 0xffd489, 0xe3a443, 28, 65);
    CGPathRelease(lid);

    if (compact) {
        solid(ctx, space, 0x211b15);
        rounded(ctx, CGRectMake(32, 35, 36, 23), 1.8);
    } else {
        CGPathRef glass = CGPathCreateWithRoundedRect(CGRectMake(31, 34, 38, 25), 2.2, 2.2, NULL);
        gradient(ctx, space, glass, 0x4c3824, 0x211b15, 34, 59);
        CGPathRelease(glass);
    }

    // A wide, tapered keyboard deck makes the silhouette read as a laptop.
    CGMutablePathRef base = CGPathCreateMutable();
    CGPathMoveToPoint(base, NULL, 21, 66);
    CGPathAddQuadCurveToPoint(base, NULL, 18, 66, 19.5, 69);
    CGPathAddQuadCurveToPoint(base, NULL, 22, 73, 27, 73);
    CGPathAddLineToPoint(base, NULL, 73, 73);
    CGPathAddQuadCurveToPoint(base, NULL, 78, 73, 80.5, 69);
    CGPathAddQuadCurveToPoint(base, NULL, 82, 66, 79, 66);
    CGPathCloseSubpath(base);
    gradient(ctx, space, base, 0xffd489, 0xe3a443, 66, 73);
    CGPathRelease(base);
    if (!compact) {
        solid(ctx, space, 0x96652d);
        rounded(ctx, CGRectMake(44.5, 66, 11, 1.8), 0.9);
    }
}

static void drawDrive(CGContextRef ctx, CGColorSpaceRef space, BOOL compact) {
    // Follow the externaldrive silhouette: a sloped lid, wide face and right LED.
    CGMutablePathRef lid = CGPathCreateMutable();
    CGPathMoveToPoint(lid, NULL, 36, 28);
    CGPathAddLineToPoint(lid, NULL, 64, 28);
    CGPathAddQuadCurveToPoint(lid, NULL, 68, 28, 70, 33);
    CGPathAddLineToPoint(lid, NULL, 80, 55);
    CGPathAddLineToPoint(lid, NULL, 20, 55);
    CGPathAddLineToPoint(lid, NULL, 30, 33);
    CGPathAddQuadCurveToPoint(lid, NULL, 32, 28, 36, 28);
    CGPathCloseSubpath(lid);
    gradient(ctx, space, lid, 0xffd489, 0x9f682f, 28, 55);
    CGPathRelease(lid);
    if (!compact) {
        solid(ctx, space, 0xffd489);
        rounded(ctx, CGRectMake(36, 32, 28, 1.4), 0.7);
    }

    CGPathRef face = CGPathCreateWithRoundedRect(CGRectMake(18, 51, 64, 22), 5, 5, NULL);
    gradient(ctx, space, face, 0xffd489, 0xe3a443, 51, 73);
    CGPathRelease(face);
    solid(ctx, space, 0x211b15);
    rounded(ctx, CGRectMake(24, 56, 52, 12), 2.6);
    if (!compact) {
        solid(ctx, space, 0x9e733b);
        rounded(ctx, CGRectMake(29, 61, 14, 2), 1);
    }
    solid(ctx, space, 0xffd489);
    CGFloat diameter = compact ? 8 : 5.5;
    CGContextFillEllipseInRect(ctx, CGRectMake(67 - diameter / 2, 62 - diameter / 2,
                                              diameter, diameter));
}

static BOOL writePNG(NSURL *url, size_t pixels, BOOL server) {
    CGColorSpaceRef space = CGColorSpaceCreateWithName(kCGColorSpaceSRGB);
    CGContextRef ctx = space ? CGBitmapContextCreate(NULL, pixels, pixels, 8, 0, space,
                                                      (CGBitmapInfo)kCGImageAlphaPremultipliedLast) : NULL;
    if (!ctx) {
        if (space) CGColorSpaceRelease(space);
        return NO;
    }
    const CGFloat unit = (CGFloat)pixels / 100.0;
    CGContextClearRect(ctx, CGRectMake(0, 0, pixels, pixels));
    CGContextTranslateCTM(ctx, 0, pixels);
    CGContextScaleCTM(ctx, unit, -unit);
    BOOL compact = pixels <= 32;
    drawTile(ctx, space, compact);
    if (server) drawDrive(ctx, space, compact);
    else drawLaptop(ctx, space, compact);

    CGImageRef image = CGBitmapContextCreateImage(ctx);
    CGImageDestinationRef png = image ? CGImageDestinationCreateWithURL((__bridge CFURLRef)url,
                                                                         CFSTR("public.png"), 1, NULL) : NULL;
    BOOL success = NO;
    if (png) {
        CGImageDestinationAddImage(png, image, NULL);
        success = CGImageDestinationFinalize(png);
        CFRelease(png);
    }
    if (image) CGImageRelease(image);
    CGContextRelease(ctx);
    CGColorSpaceRelease(space);
    return success;
}

int main(int argc, const char *argv[]) {
    @autoreleasepool {
        if (argc != 3 || (strcmp(argv[1], "Client") != 0 && strcmp(argv[1], "Server") != 0)) {
            fprintf(stderr, "usage: render-icon Client|Server OUTPUT.iconset\n");
            return 2;
        }
        BOOL server = strcmp(argv[1], "Server") == 0;
        NSURL *folder = [NSURL fileURLWithFileSystemRepresentation:argv[2] isDirectory:YES relativeToURL:nil];
        const size_t sizes[] = { 16, 32, 128, 256, 512 };
        for (size_t i = 0; i < sizeof(sizes) / sizeof(sizes[0]); i++) {
            for (size_t scale = 1; scale <= 2; scale++) {
                NSString *name = [NSString stringWithFormat:@"icon_%zux%zu%@.png", sizes[i], sizes[i],
                                  scale == 2 ? @"@2x" : @""];
                if (!writePNG([folder URLByAppendingPathComponent:name], sizes[i] * scale, server)) {
                    fprintf(stderr, "Could not write %s/%s\n", argv[2], name.UTF8String);
                    return 1;
                }
            }
        }
    }
    return 0;
}
