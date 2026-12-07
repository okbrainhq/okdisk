#import <AppKit/AppKit.h>

typedef NS_ENUM(NSInteger, ODStatusGlyph) { ODStatusGlyphStorage, ODStatusGlyphLaptop };

NSImage *ODStatusImage(ODStatusGlyph glyph, BOOL preferSystemSymbol);
void ODConfigureStatusButton(NSButton *button, NSString *name, ODStatusGlyph glyph);
void ODSetStatusButtonDetail(NSButton *button, NSString *name, NSString *detail);
