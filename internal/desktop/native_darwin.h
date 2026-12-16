#include <stdbool.h>

// Makes every window ask lunarDecideNavigation before it loads anything. Call it
// before the first window exists. False means that the guard is not in place.
bool lunarInstallNavigationGuard(void);

// Makes the app ignore a Quit that comes while it is already quitting.
void lunarInstallQuitGuard(void);

bool lunarIsMainThread(void);

// Runs the main run loop for up to the given time. Main thread only.
void lunarTurnMainLoop(double seconds);

// Shows an error and waits until it is dismissed. Any thread.
void lunarShowError(const char *title, const char *message);
