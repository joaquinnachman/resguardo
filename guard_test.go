package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fill(t *testing.T, dir string, n int, data string, mt time.Time) {
	for i := 0; i < n; i++ {
		writeFile(t, filepath.Join(dir, "Tema", fmt.Sprintf("a%03d.wav", i)), []byte(data), mt)
	}
}

func alertKinds(s *Store, id string) string {
	var k []string
	for _, a := range s.Alerts(id) {
		k = append(k, a.Kind)
	}
	return strings.Join(k, ",")
}

func TestGuardThresholds(t *testing.T) {
	s := DefaultSettings()
	for _, c := range []struct {
		touched, existing int
		want              bool
	}{{0, 0, false}, {49, 49, false}, {50, 100, true}, {60, 10000, false}, {999, 100000, false}, {1000, 100000, true}} {
		if got := suspicious(s, c.touched, c.existing); got != c.want {
			t.Errorf("%d de %d: %v", c.touched, c.existing, got)
		}
	}
	s.ChangeGuard = false
	if suspicious(s, 5000, 5000) {
		t.Error("apagado no tiene que frenar")
	}
}

// El espejo se frena si de golpe desaparece casi todo, y sigue al confirmarlo.
func TestGuardMirror(t *testing.T) {
	store, _, e, root := testEnv(t)
	base := time.Now().Add(-time.Hour)
	src, dst := filepath.Join(root, "F"), filepath.Join(root, "H")
	fill(t, src, 80, "x", base)
	writeFile(t, filepath.Join(src, "otro.txt"), []byte("1"), base)
	task := copyTask(store, "F a H", src, dst, func(t *Task) { t.Mirror, t.ContentsOnly = true, true })
	run(t, e, task.ID, false, "") // la primera copia es todo nuevo: no frena
	if len(treeOf(t, dst)) != 81 || alertKinds(store, task.ID) != "" {
		t.Fatalf("primera copia: %d archivos, avisos %q", len(treeOf(t, dst)), alertKinds(store, task.ID))
	}
	// La carpeta entera se movió: cuenta por sus archivos, no como una sola.
	if err := os.RemoveAll(filepath.Join(src, "Tema")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(src, "nuevo.txt"), []byte("n"), base)
	p, err := PreviewTask(t.Context(), store, task, store.GetSettings(), e.log)
	if err != nil || !p.Dests[0].Guard || p.Dests[0].Removed != 80 || len(p.Dests[0].Items) != 81 {
		t.Fatalf("vista previa: %+v %v", p.Dests[0].Removed, err)
	}
	run(t, e, task.ID, false, "")
	if len(treeOf(t, dst)) != 81 {
		t.Fatalf("tocó el destino: %d", len(treeOf(t, dst)))
	}
	if a := e.Status().Asks; len(a) != 1 || a[0].Kind != "frenada" || alertKinds(store, task.ID) != "frenada" {
		t.Fatalf("no preguntó: %+v", a)
	}
	// Otra corrida programada enseguida no vuelve a abrir la ventana.
	e.AskDone(e.Status().Asks[0].ID)
	e.execute(&Job{TaskID: task.ID, Reason: "programado", Kind: "tarea"})
	if len(e.Status().Asks) != 0 || alertKinds(store, task.ID) != "frenada" {
		t.Fatal("volvió a preguntar enseguida")
	}
	e.execute(&Job{TaskID: task.ID, Reason: "manual", Kind: "tarea", Approved: true})
	tr := treeOf(t, dst)
	if tr["nuevo.txt"] == nil || tr["Tema/a000.wav"] != nil || alertKinds(store, task.ID) != "" {
		t.Fatalf("confirmado no copió: %d %q", len(tr), alertKinds(store, task.ID))
	}
}

// Un virus que encripta: todo modificado. Sin espejo también se frena.
func TestGuardReplaceAll(t *testing.T) {
	store, _, e, root := testEnv(t)
	base := time.Now().Add(-time.Hour)
	src, dst := filepath.Join(root, "E"), filepath.Join(root, "D")
	fill(t, src, 60, "bueno", base)
	task := copyTask(store, "E", src, dst, nil)
	run(t, e, task.ID, false, "")
	fill(t, src, 60, "encriptado", base.Add(30*time.Minute))
	run(t, e, task.ID, false, "")
	if string(treeOf(t, dst)["E/Tema/a000.wav"]) != "bueno" {
		t.Fatal("pisó la copia buena")
	}
}

func TestGuardSync(t *testing.T) {
	store, _, e, root := testEnv(t)
	base := time.Now().Add(-time.Hour)
	src, dst := filepath.Join(root, "E"), filepath.Join(root, "G")
	fill(t, src, 60, "bueno", base)
	fill(t, dst, 60, "bueno", base)
	task := copyTask(store, "sync", src, dst, func(t *Task) { t.TwoWay, t.ContentsOnly = true, true })
	run(t, e, task.ID, false, "")
	fill(t, src, 60, "encriptado", base.Add(30*time.Minute))
	run(t, e, task.ID, false, "")
	if string(treeOf(t, dst)["Tema/a000.wav"]) != "bueno" {
		t.Fatalf("pisó la copia buena")
	}
	if a := store.Alerts(task.ID); len(a) != 1 || len(a[0].Items) != 60 {
		t.Fatalf("avisos: %+v", a)
	}
	e.execute(&Job{TaskID: task.ID, Reason: "manual", Kind: "tarea", Approved: true})
	if string(treeOf(t, dst)["Tema/a000.wav"]) != "encriptado" || len(store.Alerts(task.ID)) != 0 {
		t.Fatal("confirmado no sincronizó")
	}
}

func TestFitItems(t *testing.T) {
	now := time.Now()
	it := []planItem{{"viejo", 60, 0, now.Add(-time.Hour)}, {"nuevo", 60, 0, now}, {"chico", 10, 0, now.Add(-2 * time.Hour)}}
	skip, missing := fitItems(it, spaceMargin+100, false)
	if len(skip) != 1 || !skip["viejo"] || missing != 30 {
		t.Fatalf("%v faltan %d", skip, missing)
	}
	if skip, _ := fitItems(it, spaceMargin+130, false); skip != nil {
		t.Fatalf("entraba todo: %v", skip)
	}
	// Reemplazar libera la versión vieja, salvo que se guarde.
	rep := []planItem{{"a", 50, 50, now}, {"b", 50, 50, now}}
	if skip, _ := fitItems(rep, spaceMargin+50, false); skip != nil {
		t.Fatalf("reemplazo: %v", skip)
	}
	if skip, _ := fitItems(rep, spaceMargin+50, true); len(skip) != 1 {
		t.Fatalf("con puntos de restauración: %v", skip)
	}
}

// Si no entra todo: copia lo más nuevo, avisa y el espejo no quita nada.
func TestNoSpace(t *testing.T) {
	store, _, e, root := testEnv(t)
	defer func(f func(string) (int64, bool), c func(string) bool) { freeSpaceOf, isCloudPath = f, c }(freeSpaceOf, isCloudPath)
	free := int64(1 << 40)
	freeSpaceOf = func(string) (int64, bool) { return free, true }
	isCloudPath = func(string) bool { return false }
	base := time.Now().Add(-time.Hour)
	src, dst := filepath.Join(root, "E"), filepath.Join(root, "D")
	writeFile(t, filepath.Join(src, "sub", "movido.wav"), randBytes(100), base)
	task := copyTask(store, "E", src, dst, func(t *Task) { t.Mirror = true })
	run(t, e, task.ID, false, "")
	_ = os.Remove(filepath.Join(src, "sub", "movido.wav"))
	writeFile(t, filepath.Join(src, "sub", "viejo.wav"), randBytes(100), base)
	writeFile(t, filepath.Join(src, "sub", "nuevo.wav"), randBytes(100), base.Add(time.Minute))
	free = spaceMargin + 150
	run(t, e, task.ID, false, "")
	tr := treeOf(t, dst)
	if tr["E/sub/nuevo.wav"] == nil || tr["E/sub/viejo.wav"] != nil || tr["E/sub/movido.wav"] == nil {
		t.Fatalf("quedó: %v", keys(tr))
	}
	if a := store.Alerts(task.ID); len(a) != 1 || a[0].Kind != "espacio" || a[0].Left != 1 {
		t.Fatalf("avisos: %+v", a)
	}
	// En una unidad de nube sólo avisa en el registro; al haber lugar se completa.
	isCloudPath = func(string) bool { return true }
	run(t, e, task.ID, false, "")
	tr = treeOf(t, dst)
	if tr["E/sub/viejo.wav"] == nil || tr["E/sub/movido.wav"] != nil || len(store.Alerts(task.ID)) != 0 {
		t.Fatalf("quedó: %v", keys(tr))
	}
}

// Las copias con fecha se hacen enteras o no se hacen.
func TestNoSpaceDated(t *testing.T) {
	store, _, e, root := testEnv(t)
	defer func(f func(string) (int64, bool)) { freeSpaceOf = f }(freeSpaceOf)
	freeSpaceOf = func(string) (int64, bool) { return spaceMargin + 50, true }
	src, dst := filepath.Join(root, "E"), filepath.Join(root, "D")
	writeFile(t, filepath.Join(src, "a.wav"), randBytes(100), time.Now().Add(-time.Hour))
	task := copyTask(store, "E", src, dst, func(t *Task) { t.Separated, t.Direct = true, false })
	run(t, e, task.ID, false, "")
	if len(treeOf(t, dst)) != 0 || alertKinds(store, task.ID) != "espacio" {
		t.Fatalf("copió a medias: %v %q", keys(treeOf(t, dst)), alertKinds(store, task.ID))
	}
}
