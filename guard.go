package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// Antes de copiar (pedido de Joaquín, 22/12/2026):
//   - Freno ante cambios raros: si de golpe hay que quitar o reemplazar
//     muchísimos archivos (una carpeta movida por error, un virus que encripta),
//     ese destino no se toca y se pregunta, aunque la tarea corra sola.
//   - Espacio libre: si no entra todo, se avisa y se copia lo más nuevo que entre.

// TaskAlert es un aviso de la última corrida que espera a que alguien lo vea.
type TaskAlert struct {
	Kind    string        `json:"kind"` // frenada | espacio
	Dest    string        `json:"dest"`
	Text    string        `json:"text"`
	Changed int           `json:"changed,omitempty"`
	Removed int           `json:"removed,omitempty"`
	Total   int           `json:"total,omitempty"`
	Missing int64         `json:"missing,omitempty"` // bytes que faltan
	Left    int           `json:"left,omitempty"`    // archivos que quedaron sin copiar
	Items   []PreviewItem `json:"items,omitempty"`   // sólo en la sincronización (las copias usan la vista previa)
	AskedAt time.Time     `json:"askedAt"`
}

const (
	guardDefaultFiles = 1000
	guardMinFiles     = 50 // con menos que esto nunca frena por porcentaje
	guardPercent      = 30
	alertRepeat       = 12 * time.Hour // no abrir la ventana por lo mismo más seguido que esto
	spaceMargin       = 100 << 20      // no llenar el disco hasta el último byte
)

// suspicious: ¿es un cambio demasiado grande para hacerlo sin preguntar?
// existing es lo que hay hoy en el destino; touched, lo que se quitaría o pisaría.
func suspicious(s Settings, touched, existing int) bool {
	if !s.ChangeGuard || touched == 0 {
		return false
	}
	limit := s.ChangeGuardFiles
	if limit <= 0 {
		limit = guardDefaultFiles
	}
	if touched >= limit {
		return true
	}
	return touched >= guardMinFiles && touched*100 >= existing*guardPercent
}

func guardText(changed, removed, total int) string {
	var parts []string
	if removed > 0 {
		parts = append(parts, fmt.Sprintf("quitar %d", removed))
	}
	if changed > 0 {
		parts = append(parts, fmt.Sprintf("reemplazar %d", changed))
	}
	return fmt.Sprintf("hay que %s de los %d archivos que ya están en el destino", strings.Join(parts, " y "), total)
}

// ---------- plan de un destino ----------

type planItem struct {
	Rel   string
	Size  int64
	Old   int64 // lo que ocupa hoy en el destino (0 si es nuevo)
	MTime time.Time
}

// destPlan: qué habría que hacer en un destino, sin tocar nada.
type destPlan struct {
	New, Changed, Removed, Same int
	Bytes                       int64
	Need                        []planItem
	same                        map[string]bool
}

func (p *destPlan) existing() int { return p.Same + p.Changed + p.Removed }
func (p *destPlan) touched() int  { return p.Changed + p.Removed }

// planDest compara lo que hay para copiar (files) y todo lo que tiene el origen
// (all) con el destino. Lo usan la vista previa y la copia, así las dos dicen lo
// mismo. rc.filter, rc.srcRoot y rc.topReal tienen que estar cargados.
func (rc *RunCtx) planDest(fsys FS, root string, di int, files []Entry, all map[string]Entry, tops map[string]bool, add func(PreviewItem)) (*destPlan, error) {
	if add == nil {
		add = func(PreviewItem) {}
	}
	p := &destPlan{same: map[string]bool{}}
	suffix := ""
	if rc.task.Encrypt && rc.task.Password != "" {
		suffix = ".rsg"
	}
	for _, e := range files {
		if err := rc.ctx.Err(); err != nil {
			return nil, err
		}
		if e.Dir {
			continue
		}
		st, err := fsys.Stat(fsys.Join(root, e.Rel) + suffix)
		switch {
		case err != nil:
			p.New++
			p.Bytes += e.Size
			p.Need = append(p.Need, planItem{e.Rel, e.Size, 0, e.MTime})
			add(PreviewItem{Rel: e.Rel, Size: e.Size, Kind: "nuevo"})
		case suffix != "":
			// Cifrado: no se puede saber si cambió, se copia siempre.
			p.Same++
			p.Need = append(p.Need, planItem{e.Rel, e.Size, st.Size(), e.MTime})
		case st.Size() != e.Size || absDur(st.ModTime().Sub(e.MTime)) > 2*time.Second:
			p.Changed++
			p.Bytes += e.Size
			p.Need = append(p.Need, planItem{e.Rel, e.Size, st.Size(), e.MTime})
			add(PreviewItem{Rel: e.Rel, Size: e.Size, Kind: "modificado"})
		default:
			p.Same++
			p.same[e.Rel] = true
		}
	}
	if !rc.task.Mirror {
		return p, nil
	}
	// Lo que el espejo quitaría: lo que está dentro de las carpetas del origen y ya no existe ahí.
	folded, foldedTops := foldKeys(all), foldKeys(tops)
	var walk func(dir, rel string, gone bool)
	walk = func(dir, rel string, gone bool) {
		ents, err := fsys.ReadDir(dir)
		if err != nil || rc.ctx.Err() != nil {
			return
		}
		for _, de := range ents {
			n := de.Name()
			if n == "." || n == ".." {
				continue
			}
			r := rel + "/" + n
			if !gone && (underAny(r, rc.unreadable) || mirrorFilteredOut(rc.filter, rc.srcRoot, rc.topReal, r, de)) {
				continue
			}
			if de.IsDir() {
				walk(fsys.Join(dir, n), r, gone)
				continue
			}
			if _, ok := folded[strings.TrimSuffix(relKey(r), suffix)]; !ok || gone {
				p.Removed++
				add(PreviewItem{Rel: r, Size: de.Size(), Kind: "quitar"})
			}
		}
	}
	for t, isDir := range tops {
		if isDir {
			walk(fsys.Join(root, t), t, false)
		}
	}
	// Con "sólo lo de adentro": lo que Resguardo había copiado al primer nivel y
	// ya no está en el origen. Una carpeta cuenta por todos sus archivos.
	if isContentsOnly(rc.task) && rc.sourceReadable() {
		managed := rc.managedTops(di)
		if ents, err := fsys.ReadDir(root); err == nil {
			for _, de := range ents {
				n := de.Name()
				if _, ok := foldedTops[relKey(n)]; ok || isReservedTop(n) || underAny(n, rc.unreadable) || !managed[strings.ToLower(n)] ||
					mirrorFilteredOut(rc.filter, rc.srcRoot, rc.topReal, n, de) {
					continue
				}
				if de.IsDir() {
					walk(fsys.Join(root, n), n, true)
					continue
				}
				p.Removed++
				add(PreviewItem{Rel: n, Size: de.Size(), Kind: "quitar"})
			}
		}
	}
	return p, rc.ctx.Err()
}

// checkGuard devuelve un error si el cambio es demasiado grande y nadie lo aprobó.
func (rc *RunCtx) checkGuard(p *destPlan, dest string) error {
	if rc.approved || !suspicious(rc.settings, p.touched(), p.existing()) {
		return nil
	}
	txt := guardText(p.Changed, p.Removed, p.existing())
	rc.alerts = append(rc.alerts, TaskAlert{Kind: "frenada", Dest: dest, Text: txt, Changed: p.Changed, Removed: p.Removed, Total: p.existing()})
	return fmt.Errorf("se frenó antes de tocar nada: %s. Revisalo y confirmá en la tarea", txt)
}

// ---------- espacio libre ----------

// freeSpaceOf se puede cambiar en las pruebas.
var freeSpaceOf = freeSpace

// freeAt: bytes libres en el disco de una ruta que puede no existir todavía.
func freeAt(p string) (int64, bool) {
	for q := filepath.Clean(p); ; q = filepath.Dir(q) {
		if _, err := os.Stat(q); err == nil {
			return freeSpaceOf(q)
		}
		if filepath.Dir(q) == q {
			return 0, false
		}
	}
}

// isCloudPath: la unidad de un programa de nube (Google Drive para escritorio y
// parecidos). El espacio que informan no es confiable: ahí sólo se avisa.
var isCloudPath = func(p string) bool {
	if runtime.GOOS == "darwin" && strings.Contains(p, "/Library/CloudStorage/") {
		return true
	}
	root := volumeRoot(p)
	if root == "" {
		return false
	}
	for _, n := range []string{"Mi unidad", "My Drive", "Unidades compartidas", "Shared drives", ".shortcut-targets-by-id"} {
		if _, err := os.Stat(filepath.Join(root, n)); err == nil {
			return true
		}
	}
	return false
}

// fitItems elige qué entra en el espacio libre. Si no entra todo, primero lo más
// nuevo. keepOld: lo reemplazado queda guardado (puntos de restauración), así que
// no libera lugar. Devuelve lo que NO entra y cuántos bytes faltan.
func fitItems(items []planItem, free int64, keepOld bool) (skip map[string]bool, missing int64) {
	try := func(list []planItem) (map[string]bool, int64) {
		left, short := free-spaceMargin, int64(0)
		out := map[string]bool{}
		for _, it := range list {
			// La copia se escribe entera al lado de la vieja antes de reemplazarla.
			if it.Size > left {
				out[it.Rel] = true
				short += it.Size
				continue
			}
			left -= it.Size
			if !keepOld {
				left += it.Old
			}
		}
		if len(out) == 0 {
			return nil, 0
		}
		if left > 0 {
			short -= left
		}
		return out, max(short, 1)
	}
	if skip, _ = try(items); len(skip) == 0 {
		return nil, 0
	}
	sorted := append([]planItem{}, items...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].MTime.After(sorted[j].MTime) })
	return try(sorted)
}

// checkSpace mira si lo que falta copiar entra en el destino. Devuelve lo que
// hay que dejar afuera (nil si entra todo o no se puede saber).
func (rc *RunCtx) checkSpace(fsys FS, path, dest string, need []planItem, keepOld bool) map[string]bool {
	if fsys.Kind() != "local" || len(need) == 0 {
		return nil
	}
	free, ok := freeAt(path)
	if !ok {
		return nil
	}
	skip, missing := fitItems(need, free, keepOld)
	if len(skip) == 0 {
		return nil
	}
	if isCloudPath(path) {
		rc.log.Warn("%s informa %s libres y lo que hay para copiar podría no entrar. Se intenta igual", dest, humanBytes(free))
		return nil
	}
	txt := fmt.Sprintf("no entra todo: faltan %s. Se copia lo más nuevo y %s sin copiar", humanBytes(missing),
		plural(len(skip), "queda 1 archivo", fmt.Sprintf("quedan %d archivos", len(skip))))
	if len(skip) == len(need) {
		txt = fmt.Sprintf("no entra nada de lo que hay para copiar: faltan %s", humanBytes(missing))
	}
	rc.alerts = append(rc.alerts, TaskAlert{Kind: "espacio", Dest: dest, Text: txt, Missing: missing, Left: len(skip)})
	rc.fail("Destino %s: %s", dest, txt)
	return skip
}

// spaceForAll: para las copias que siempre se hacen enteras (con fecha, comprimidas).
func (rc *RunCtx) spaceForAll(fsys FS, path, dest string, total int64) error {
	if fsys.Kind() != "local" || total == 0 {
		return nil
	}
	free, ok := freeAt(path)
	if !ok || total <= free-spaceMargin {
		return nil
	}
	if isCloudPath(path) {
		rc.log.Warn("%s informa %s libres y hacen falta %s. Se intenta igual", dest, humanBytes(free), humanBytes(total))
		return nil
	}
	missing := total - (free - spaceMargin)
	txt := fmt.Sprintf("no entra: hacen falta %s y faltan %s. No se copió", humanBytes(total), humanBytes(missing))
	rc.alerts = append(rc.alerts, TaskAlert{Kind: "espacio", Dest: dest, Text: txt, Missing: missing})
	return fmt.Errorf("%s", txt)
}

// ---------- avisos ----------

// saveAlerts deja los avisos de esta corrida en la tarea y abre la ventana, salvo
// que ya se haya preguntado por lo mismo hace poco.
func (e *Engine) saveAlerts(t Task, alerts []TaskAlert, reason string) {
	old := e.store.Alerts(t.ID)
	ask := map[string]string{}
	now := time.Now()
	for i := range alerts {
		a := &alerts[i]
		a.AskedAt = now
		again := true
		for _, o := range old {
			if o.Kind == a.Kind && o.Dest == a.Dest && now.Sub(o.AskedAt) < alertRepeat {
				again = false
				a.AskedAt = o.AskedAt
			}
		}
		if again || reason == "manual" {
			ask[a.Kind] = a.Dest
		}
	}
	if len(old) > 0 || len(alerts) > 0 {
		e.store.SetAlerts(t.ID, alerts)
		_ = e.store.SaveState(t.ID)
	}
	for _, kind := range []string{"frenada", "espacio"} {
		if dest, ok := ask[kind]; ok {
			e.AddAsk(ConnectAsk{TaskID: t.ID, Task: t.Name, Kind: kind, Drive: dest})
			continue
		}
		still := false
		for _, a := range alerts {
			still = still || a.Kind == kind
		}
		if !still {
			e.ClearAsks(t.ID, kind)
		}
	}
}

func (s *Store) Alerts(taskID string) []TaskAlert {
	st := s.State(taskID)
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]TaskAlert{}, st.Alerts...)
}

func (s *Store) SetAlerts(taskID string, a []TaskAlert) {
	st := s.State(taskID)
	s.mu.Lock()
	st.Alerts = a
	s.mu.Unlock()
}
