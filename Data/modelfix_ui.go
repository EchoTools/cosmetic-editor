package data

import (
	"fmt"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
)

// ModelFixButtons are the chassis, booster and bracer tools that need no
// Blender: repair an imported model, take the player's tint and emissive off
// it, and the same for every modded item of the category. models gives the
// selected item's model hashes. PC only.
func ModelFixButtons(s *AppState, category string, models func() []string) []fyne.CanvasObject {
	if s.Platform() != PlatformPC || IsAndroid() {
		return nil
	}
	fix := widget.NewButtonWithIcon("Fix Model (colour, shine, shading)", theme.ViewRefreshIcon(), func() {
		runModelFix(s, "Fixing model...", [][]string{models()}, false)
	})
	plain := widget.NewButtonWithIcon("No Tints or Emissive", theme.ColorPaletteIcon(), func() {
		runModelFix(s, "Removing tints and emissive...", [][]string{models()}, true)
	})
	all := widget.NewButtonWithIcon(fmt.Sprintf("No Tints or Emissive: All Modded %s", category), theme.ColorPaletteIcon(), func() {
		idx := s.ModdedItems(category)
		if len(idx) == 0 {
			dialog.ShowInformation("Nothing to do", fmt.Sprintf("No %s have a model staged in %s.", category, s.Platform().InputDirName()), s.Window)
			return
		}
		var items [][]string
		for _, i := range idx {
			items = append(items, ItemModels(category, s.CosmeticList.CosmeticEntries[i]))
		}
		dialog.ShowConfirm("No Tints or Emissive",
			fmt.Sprintf("Fix %d modded %s and take the player's tint and emissive colour off them?\nFiles it replaces are backed up to Settings/mod_backups.", len(items), category),
			func(ok bool) {
				if ok {
					runModelFix(s, "Removing tints and emissive...", items, true)
				}
			}, s.Window)
	})
	return []fyne.CanvasObject{fix, plain, all}
}

func runModelFix(s *AppState, title string, items [][]string, removeTints bool) {
	loading := dialog.NewCustom(title, "Please wait", widget.NewProgressBarInfinite(), s.Window)
	loading.Show()
	go func() {
		rep := &FixReport{}
		var err error
		for _, models := range items {
			if err = s.FixModels(models, removeTints, rep); err != nil {
				break
			}
		}
		fyne.Do(func() {
			loading.Hide()
			if err != nil {
				dialog.ShowError(err, s.Window)
				return
			}
			ShowFixReport(s, rep, "Repack to see it in game.")
		})
	}()
}

// ShowFixReport shows what a model fix changed.
func ShowFixReport(s *AppState, rep *FixReport, footer string) {
	text := widget.NewLabel(rep.String() + "\n" + footer)
	text.Wrapping = fyne.TextWrapWord
	scroll := container.NewVScroll(text)
	scroll.SetMinSize(fyne.NewSize(560, 320))
	dialog.NewCustom("Model fix", "Close", scroll, s.Window).Show()
}

// FixAfterImport repairs freshly imported models (no tint changes) and returns
// a line for the import's success message.
func FixAfterImport(s *AppState, models []string) string {
	rep := &FixReport{}
	if err := s.FixModels(models, false, rep); err != nil {
		return "\nModel fix failed: " + err.Error()
	}
	if len(rep.Changed) == 0 {
		return ""
	}
	return fmt.Sprintf("\nModel fix: %d change(s) (colour slot, shine, normals).", len(rep.Changed))
}
