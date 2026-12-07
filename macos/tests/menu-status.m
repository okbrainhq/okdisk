#import "MenuStatus.h"

#define CHECK(predicate, message) do { if (!(predicate)) { fprintf(stderr, "%s\n", message); return 1; } } while (0)

int main(void) {
    @autoreleasepool {
        // Exercise real AppKit buttons without creating a status item or running either app.
        [NSApplication sharedApplication];
        NSButton *server = [[NSButton alloc] initWithFrame:NSZeroRect];
        NSButton *client = [[NSButton alloc] initWithFrame:NSZeroRect];
        ODConfigureStatusButton(server, @"OKDisk Server", ODStatusGlyphStorage);
        ODConfigureStatusButton(client, @"OKDisk Client", ODStatusGlyphLaptop);
        NSArray *buttons = @[server, client];
        NSArray *names = @[@"OKDisk Server", @"OKDisk Client"];
        for (NSUInteger i = 0; i < buttons.count; i++) {
            NSButton *button = buttons[i];
            NSString *name = names[i];
            CHECK(button.title.length == 0 && button.imagePosition == NSImageOnly, "Status button must be icon-only");
            CHECK(button.image != nil && button.image.isTemplate, "Status icon must be a template image");
            CHECK([button.accessibilityLabel isEqualToString:name], "Status button must expose its own app name to accessibility");
            CHECK([button.toolTip isEqualToString:[name stringByAppendingString:@": Stopped"]], "Initial tooltip must name the app and state");
            ODSetStatusButtonDetail(button, name, @"Running");
            CHECK([button.toolTip isEqualToString:[name stringByAppendingString:@": Running"]], "Tooltip must refresh without losing the app name");
            CHECK([button.accessibilityLabel isEqualToString:name], "A status change must preserve the accessibility label");
        }
        NSData *serverIcon = server.image.TIFFRepresentation;
        NSData *clientIcon = client.image.TIFFRepresentation;
        CHECK(serverIcon.length && clientIcon.length && ![serverIcon isEqual:clientIcon], "Status icons must render and differ");
        NSImage *serverFallback = ODStatusImage(ODStatusGlyphStorage, NO);
        NSImage *clientFallback = ODStatusImage(ODStatusGlyphLaptop, NO);
        NSData *serverBitmap = serverFallback.TIFFRepresentation;
        NSData *clientBitmap = clientFallback.TIFFRepresentation;
        CHECK(serverFallback.isTemplate && clientFallback.isTemplate && serverBitmap.length && clientBitmap.length &&
              ![serverBitmap isEqual:clientBitmap], "Fallback glyphs must also render as distinct template images");
        puts("PASS: icon-only Client and Server status buttons, distinct glyphs/fallbacks, accessible names and tooltips");
    }
    return 0;
}
