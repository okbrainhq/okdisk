#import "MenuStatus.h"

static NSImage *fallbackImage(ODStatusGlyph glyph) {
    return [NSImage imageWithSize:NSMakeSize(18, 16) flipped:NO drawingHandler:^BOOL(NSRect rect) {
        (void)rect;
        // Only the alpha mask matters for a template image.
        [NSColor.blackColor set];
        if (glyph == ODStatusGlyphStorage) {
            for (NSInteger y = 2; y <= 9; y += 7) {
                NSBezierPath *bay = [NSBezierPath bezierPathWithRoundedRect:NSMakeRect(2, y, 14, 5)
                                                                  xRadius:1.5 yRadius:1.5];
                bay.lineWidth = 1.25;
                [bay stroke];
                [[NSBezierPath bezierPathWithOvalInRect:NSMakeRect(4, y + 1.5, 2, 2)] fill];
            }
        } else {
            NSBezierPath *screen = [NSBezierPath bezierPathWithRoundedRect:NSMakeRect(3, 4, 12, 9)
                                                                 xRadius:1.5 yRadius:1.5];
            screen.lineWidth = 1.25;
            [screen stroke];
            [[NSBezierPath bezierPathWithRoundedRect:NSMakeRect(0.5, 2, 17, 1.5)
                                            xRadius:0.75 yRadius:0.75] fill];
        }
        return YES;
    }];
}

NSImage *ODStatusImage(ODStatusGlyph glyph, BOOL preferSystemSymbol) {
    NSImage *image = nil;
    if (preferSystemSymbol) {
        NSString *symbol = glyph == ODStatusGlyphStorage ? @"externaldrive" : @"laptopcomputer";
        NSImageSymbolConfiguration *config = [NSImageSymbolConfiguration configurationWithPointSize:14
                                                                                             weight:NSFontWeightMedium];
        image = [[NSImage imageWithSystemSymbolName:symbol accessibilityDescription:nil] imageWithSymbolConfiguration:config];
    }
    if (!image) image = fallbackImage(glyph);
    image.template = YES;
    return image;
}

void ODSetStatusButtonDetail(NSButton *button, NSString *name, NSString *detail) {
    button.toolTip = [NSString stringWithFormat:@"%@: %@", name, detail];
}

void ODConfigureStatusButton(NSButton *button, NSString *name, ODStatusGlyph glyph) {
    button.title = @"";
    button.image = ODStatusImage(glyph, YES);
    button.imagePosition = NSImageOnly;
    button.imageScaling = NSImageScaleNone;
    [button setAccessibilityLabel:name];
    ODSetStatusButtonDetail(button, name, @"Stopped");
}
