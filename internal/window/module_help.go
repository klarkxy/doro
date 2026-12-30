package window

import "github.com/klarkxy/doro/mode"

// Both overlays inherit ListAvailable from windowCatalog. They add only
// native bindings, so package help can still verify the base registration.
func (o *windowOverlayRegistry) UnwrapModuleSources() mode.ModuleRegistry         { return o.base }
func (o *windowOverlayRegistry) UnwrapInMemoryHelp() mode.ModuleRegistry          { return o.base }
func (o *deferredWindowOverlayRegistry) UnwrapModuleSources() mode.ModuleRegistry { return o.base }
func (o *deferredWindowOverlayRegistry) UnwrapInMemoryHelp() mode.ModuleRegistry  { return o.base }
