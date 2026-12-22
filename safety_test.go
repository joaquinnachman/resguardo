package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Pruebas de la revisión del 22/12/2026: casos en los que se podía perder una copia.

func copyTask(store *Store, name, src, dst string, f func(*Task)) Task {
	t := NewTask()
	t.Name = name
	simplifyTask(&t)
	t.Sources = []Location{{Path: src}}
	t.Destinations = []Location{{Path: dst}}
	if f != nil {
		f(&t)
	}
	store.PutTask(t)
	return t
}

// La limpieza de puntos de restauración no toca las versiones de otras tareas.
func TestPruneKeepsProjectVersions(t *testing.T) {
	store, _, e, root := testEnv(t)
	base := time.Now().Add(-time.Hour)
	src, dst := filepath.Join(root, "E"), filepath.Join(root, "F")
	writeFile(t, filepath.Join(src, "a.txt"), []byte("1"), base)
	for _, p := range []string{"Ableton", "Cubase", "Mezclas", "Motel", "ProTools", "Zeta"} {
		writeFile(t, filepath.Join(dst, restorePointsDir, p, "Versiones anteriores", "x.als"), []byte("v"), base)
	}
	task := copyTask(store, "x", src, dst, func(t *Task) { t.RestorePoints = true })
	run(t, e, task.ID, false, "")
	if n := len(treeOf(t, filepath.Join(dst, restorePointsDir))); n != 6 {
		t.Fatalf("quedaron %d de 6 versiones de proyectos", n)
	}
}

// Espejar un disco que tiene sus propias versiones no toca las del destino.
func TestMirrorKeepsReservedFolders(t *testing.T) {
	store, _, e, root := testEnv(t)
	base := time.Now().Add(-time.Hour)
	src, dst := filepath.Join(root, "F"), filepath.Join(root, "H")
	writeFile(t, filepath.Join(src, "a.txt"), []byte("1"), base)
	writeFile(t, filepath.Join(src, restorePointsDir, "2026-12-01 10.00.00", "de F.txt"), []byte("f"), base)
	writeFile(t, filepath.Join(dst, restorePointsDir, "2026-12-02 10.00.00", "de H.txt"), []byte("h"), base)
	task := copyTask(store, "x", src, dst, func(t *Task) { t.Mirror, t.ContentsOnly = true, true })
	run(t, e, task.ID, false, "")
	if treeOf(t, dst)[restorePointsDir+"/2026-12-02 10.00.00/de H.txt"] == nil {
		t.Fatal("el espejo sacó las versiones guardadas en el destino")
	}
}

// Si sólo cambiaron las mayúsculas (Windows/Mac), el espejo no borra la copia.
func TestMirrorIgnoresCase(t *testing.T) {
	store, _, e, root := testEnv(t)
	defer func(v bool) { foldRel = v }(foldRel)
	foldRel = true
	base := time.Now().Add(-time.Hour)
	src, dst := filepath.Join(root, "E"), filepath.Join(root, "F")
	writeFile(t, filepath.Join(src, "Tema", "Voz.wav"), []byte("1"), base)
	writeFile(t, filepath.Join(dst, "E", "Tema", "voz.WAV"), []byte("1"), base)
	task := copyTask(store, "x", src, dst, func(t *Task) { t.Mirror = true })
	run(t, e, task.ID, false, "")
	if treeOf(t, dst)["E/Tema/voz.WAV"] == nil {
		t.Fatal("el espejo borró la copia por una mayúscula")
	}
}

// Lo que no se pudo leer del origen no cuenta como borrado.
func TestMirrorKeepsUnreadable(t *testing.T) {
	store, log, _, root := testEnv(t)
	dst := filepath.Join(root, "F")
	writeFile(t, filepath.Join(dst, "E", "Tema", "Audio", "voz.wav"), []byte("1"), time.Now())
	writeFile(t, filepath.Join(dst, "E", "Tema", "viejo.wav"), []byte("1"), time.Now())
	task := copyTask(store, "x", filepath.Join(root, "E"), dst, func(t *Task) { t.Mirror = true })
	rc := &RunCtx{store: store, log: log, prog: &Progress{Started: time.Now()}, task: task, settings: store.GetSettings(), unreadable: []string{"E/Tema/Audio"}}
	rc.mirrorClean(LocalFS{}, dst, map[string]Entry{}, map[string]bool{"E": true, "E/Tema": true, "E/Tema/Audio": true}, map[string]bool{"E": true}, 0)
	got := treeOf(t, dst)
	if got["E/Tema/Audio/voz.wav"] == nil || got["E/Tema/viejo.wav"] != nil {
		t.Fatalf("%v", keys(got))
	}
}

// Si no se puede guardar la versión anterior, la copia vieja no se pisa.
func TestNoOverwriteWithoutRestorePoint(t *testing.T) {
	store, _, e, root := testEnv(t)
	base := time.Now().Add(-time.Hour)
	src, dst := filepath.Join(root, "E"), filepath.Join(root, "F")
	writeFile(t, filepath.Join(src, "a.txt"), []byte("nuevo"), time.Now())
	writeFile(t, filepath.Join(dst, "E", "a.txt"), []byte("viejo"), base)
	writeFile(t, filepath.Join(dst, restorePointsDir), []byte("esto es un archivo"), base) // impide crear la carpeta
	task := copyTask(store, "x", src, dst, func(t *Task) { t.RestorePoints = true })
	run(t, e, task.ID, false, "")
	if string(treeOf(t, dst)["E/a.txt"]) != "viejo" {
		t.Fatal("pisó el archivo sin guardar la versión anterior")
	}
	if store.History(task.ID)[0].Status != "errores" {
		t.Fatal("tenía que avisar el error")
	}
}

func TestRestorePointUndo(t *testing.T) {
	store, log, _, root := testEnv(t)
	f := filepath.Join(root, "a.txt")
	writeFile(t, f, []byte("bueno"), time.Now())
	rc := &RunCtx{store: store, log: log}
	undo, err := rc.keepRestorePoint(LocalFS{}, root, "2026-12-22 10.00.00", "a.txt", f)
	if err != nil {
		t.Fatal(err)
	}
	undo() // la copia nueva falló
	if b, _ := os.ReadFile(f); string(b) != "bueno" {
		t.Fatal("el destino quedó sin el archivo")
	}
}

// Con dos destinos y uno desconectado, se copia al que está.
func TestOneOfTwoDestinationsMissing(t *testing.T) {
	store, _, e, root := testEnv(t)
	usb := filepath.Join(root, "USB")
	old := rootOfPath
	rootOfPath = func(p string) string {
		if strings.HasPrefix(p, usb) {
			return usb
		}
		return ""
	}
	defer func() { rootOfPath = old }()
	writeFile(t, filepath.Join(root, "E", "a.txt"), []byte("1"), time.Now().Add(-time.Hour))
	task := copyTask(store, "x", filepath.Join(root, "E"), filepath.Join(root, "F"), func(t *Task) {
		t.Destinations = append(t.Destinations, Location{Path: filepath.Join(usb, "BK")})
	})
	run(t, e, task.ID, false, "")
	if treeOf(t, filepath.Join(root, "F"))["E/a.txt"] == nil {
		t.Fatal("no copió al destino que sí estaba")
	}
	if _, err := os.Stat(usb); err == nil {
		t.Fatal("inventó el disco que faltaba")
	}
	if len(e.Waiting(task.ID)) != 1 {
		t.Fatal("tenía que quedar esperando el otro disco")
	}
	os.MkdirAll(usb, 0o755)
	run(t, e, task.ID, false, "")
	if treeOf(t, usb)["BK/E/a.txt"] == nil || len(e.Waiting(task.ID)) != 0 {
		t.Fatal("no completó el segundo destino")
	}
}

// Un lado que aparece vacío de golpe no se toma como "se borró todo".
func TestSyncEmptySide(t *testing.T) {
	store, log, e, root := testEnv(t)
	base := time.Now().Add(-time.Hour)
	A, D := filepath.Join(root, "E"), filepath.Join(root, "G")
	for _, n := range []string{"1", "2", "3", "4", "5", "6"} {
		writeFile(t, filepath.Join(A, "Auto Saves", n+".bak"), []byte(n), base)
		writeFile(t, filepath.Join(D, "E", "Auto Saves", n+".bak"), []byte(n), base)
	}
	task := copyTask(store, "x", A, D, func(t *Task) { t.TwoWay = true })
	run(t, e, task.ID, false, "")
	os.RemoveAll(filepath.Join(A, "Auto Saves"))
	run(t, e, task.ID, false, "")
	if n := len(treeOf(t, filepath.Join(D, "E"))); n != 6 {
		dumpLog(t, log)
		t.Fatalf("vació el destino: quedan %d", n)
	}
	if len(store.State(task.ID).SyncPending) != 0 || len(store.State(task.ID).Sync) != 6 {
		t.Fatal("tenía que dejar todo como estaba")
	}
}
