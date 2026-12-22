package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// Vista previa de una copia: qué se copiaría (y qué quitaría el espejo) en
// cada destino, sin copiar nada. Para las tareas de copia sin comprimir.

type PreviewItem struct {
	Rel  string `json:"rel"`
	Size int64  `json:"size"`
	Kind string `json:"kind"` // nuevo | modificado | quitar
}

type PreviewDest struct {
	Dest    string        `json:"dest"`
	New     int           `json:"new"`
	Changed int           `json:"changed"`
	Removed int           `json:"removed"`
	Bytes   int64         `json:"bytes"`
	Items   []PreviewItem `json:"items"`
	More    int           `json:"more"`
	Error   string        `json:"error,omitempty"`
	Total   int           `json:"total"`             // cuántos hay hoy en el destino
	Guard   bool          `json:"guard,omitempty"`   // cambio raro: hay que confirmarlo
	Free    int64         `json:"free,omitempty"`    // espacio libre
	NoFit   int           `json:"noFit,omitempty"`   // archivos que no entran
	Missing int64         `json:"missing,omitempty"` // bytes que faltan
	Cloud   bool          `json:"cloud,omitempty"`   // unidad de nube: el espacio libre no es confiable
}

type TaskPreview struct {
	Supported bool          `json:"supported"`
	Why       string        `json:"why,omitempty"`
	Files     int           `json:"files"`
	Dests     []PreviewDest `json:"dests"`
}

// La lista va entera (pedido de Joaquín): el tope sólo evita respuestas absurdas.
const previewMaxItems = 500000

func previewSupported(t Task) (bool, string) {
	if t.TwoWay {
		return false, "La sincronización en los dos sentidos muestra sus cambios al terminar."
	}
	if t.Type != TypeFull || t.Separated || !(t.Compression == "" || t.Compression == "ninguna") {
		return false, "La vista previa es para las tareas de copia sin comprimir."
	}
	for _, s := range t.Sources {
		if s.Kind == "ftp" || s.Kind == "sftp" {
			return false, "La vista previa no está disponible con orígenes remotos."
		}
	}
	return true, ""
}

func PreviewTask(ctx context.Context, st *Store, task Task, settings Settings, log *Logger) (TaskPreview, error) {
	out := TaskPreview{Dests: []PreviewDest{}}
	if ok, why := previewSupported(task); !ok {
		out.Why = why
		return out, nil
	}
	out.Supported = true
	rc := &RunCtx{ctx: ctx, store: st, task: task, settings: settings, log: log}
	filter, err := NewFilter(&task)
	if err != nil {
		return out, err
	}
	var srcPaths []string
	for _, s := range task.Sources {
		p := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s.Path), "?D?"), "?F?")
		srcPaths = append(srcPaths, expandTokens(p, &task))
	}
	entries, _, err := ScanSources(ctx, srcPaths, ScanOptions{Subdirs: task.IncludeSubdirs, AbsolutePaths: task.AbsolutePaths,
		ContentsOnly: isContentsOnly(task), FollowReparse: !settings.IgnoreReparsePoints, Filter: filter, Unreadable: &rc.unreadable}, log)
	if err != nil {
		return out, err
	}
	files := map[string]Entry{}
	var list []Entry
	tops := map[string]bool{}
	rc.filter, rc.topReal = filter, map[string]string{}
	if isContentsOnly(task) && len(srcPaths) == 1 {
		rc.srcRoot = srcPaths[0]
	}
	for _, e := range entries {
		if !strings.Contains(e.Rel, "/") {
			tops[e.Rel] = e.Dir
			rc.topReal[e.Rel] = e.Real
		}
		if !e.Dir {
			files[e.Rel] = e
			list = append(list, e)
		}
	}
	out.Files = len(files)
	sort.Slice(list, func(i, j int) bool { return list[i].Rel < list[j].Rel })
	for di, dest := range task.Destinations {
		pd := PreviewDest{Dest: describeLocation(dest), Items: []PreviewItem{}}
		add := func(it PreviewItem) {
			if len(pd.Items) < previewMaxItems {
				pd.Items = append(pd.Items, it)
			} else {
				pd.More++
			}
		}
		if miss := missingRoot(dest); miss != "" {
			pd.Error = miss + " no está conectado"
			out.Dests = append(out.Dests, pd)
			continue
		}
		fsys, base, err := openFS(dest, settings)
		if err != nil {
			pd.Error = err.Error()
			out.Dests = append(out.Dests, pd)
			continue
		}
		base = expandTokens(base, &task)
		_, root, _ := rc.destLayout(fsys, base, TypeFull, "")
		if plan, perr := rc.planDest(fsys, root, di, list, files, tops, add); perr == nil {
			pd.New, pd.Changed, pd.Removed, pd.Bytes, pd.Total = plan.New, plan.Changed, plan.Removed, plan.Bytes, plan.existing()
			pd.Guard = suspicious(settings, plan.touched(), plan.existing())
			if fsys.Kind() == "local" {
				if free, ok := freeAt(root); ok {
					pd.Free = free
					skip, missing := fitItems(plan.Need, free, task.RestorePoints)
					pd.NoFit, pd.Missing = len(skip), missing
					pd.Cloud = len(skip) > 0 && isCloudPath(root)
				}
			}
		}
		fsys.Close()
		out.Dests = append(out.Dests, pd)
	}
	if ctx.Err() != nil {
		return out, fmt.Errorf("se canceló")
	}
	return out, nil
}
