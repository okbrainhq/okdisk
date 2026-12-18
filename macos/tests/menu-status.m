#import "MenuStatus.h"

#define CHECK(predicate, message) do { if (!(predicate)) { fprintf(stderr, "%s\n", message); return 1; } } while (0)

int main(void) {
    @autoreleasepool {
        // Exercise a real AppKit button without creating a status item or running the app.
        [NSApplication sharedApplication];
        NSButton *server = [[NSButton alloc] initWithFrame:NSZeroRect];
        NSString *name = @"OKDisk Server";
        ODConfigureStatusButton(server, name, ODStatusGlyphStorage);
        CHECK(server.title.length == 0 && server.imagePosition == NSImageOnly, "Status button must be icon-only");
        CHECK(server.image != nil && server.image.isTemplate, "Status icon must be a template image");
        CHECK([server.accessibilityLabel isEqualToString:name], "Status button must expose its app name to accessibility");
        CHECK([server.toolTip isEqualToString:[name stringByAppendingString:@": Stopped"]], "Initial tooltip must name the app and state");
        ODSetStatusButtonDetail(server, name, @"Running");
        CHECK([server.toolTip isEqualToString:[name stringByAppendingString:@": Running"]], "Tooltip must refresh without losing the app name");
        CHECK([server.accessibilityLabel isEqualToString:name], "A status change must preserve the accessibility label");
        NSData *serverIcon = server.image.TIFFRepresentation;
        CHECK(serverIcon.length > 0, "Status icon must render");
        NSImage *serverFallback = ODStatusImage(ODStatusGlyphStorage, NO);
        NSData *serverBitmap = serverFallback.TIFFRepresentation;
        CHECK(serverFallback.isTemplate && serverBitmap.length > 0, "Fallback glyph must also render as a template image");
        puts("PASS: icon-only Server status button, template glyph/fallback, accessible name and tooltip");
    }
    return 0;
}
