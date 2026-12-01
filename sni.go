package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"
	"github.com/godbus/dbus/v5/prop"
)

const (
	sniIface   = "org.kde.StatusNotifierItem"
	sniPath    = dbus.ObjectPath("/StatusNotifierItem")
	menuIface  = "com.canonical.dbusmenu"
	menuPath   = dbus.ObjectPath("/MenuBar")
	watchIface = "org.kde.StatusNotifierWatcher"
	watchPath  = dbus.ObjectPath("/StatusNotifierWatcher")

	menuRoot      int32 = 0
	menuInfo      int32 = 1
	menuSeparator int32 = 2
	menuRefresh   int32 = 3
	menuQuit      int32 = 4
	menuLinkBase  int32 = 10
)

// Field order and types below match the D-Bus signatures godbus marshals.
type ToolTip struct {
	IconName   string
	IconPixmap []Pixmap
	Title      string
	Subtitle   string
}

type menuLayout struct {
	ID       int32
	Props    map[string]dbus.Variant
	Children []dbus.Variant
}

type menuItemProps struct {
	ID    int32
	Props map[string]dbus.Variant
}

type menuEvent struct {
	ID        int32
	EventID   string
	Data      dbus.Variant
	Timestamp uint32
}

type Tray struct {
	conn    *dbus.Conn
	busName string

	onRefresh func()
	onQuit    func()

	links []Link

	props     *prop.Properties
	menuProps *prop.Properties

	mu         sync.Mutex
	info       string
	revision   uint32
	missing    bool
	missingMsg string

	closeOnce sync.Once
}

func NewTray(links []Link, onRefresh, onQuit func()) (*Tray, error) {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return nil, fmt.Errorf("connect to session bus: %w", err)
	}

	t := &Tray{
		conn:      conn,
		busName:   fmt.Sprintf("org.kde.StatusNotifierItem-%d-1", os.Getpid()),
		onRefresh: onRefresh,
		onQuit:    onQuit,
		links:     links,
		info:      "Loading contributions…",
		revision:  1,
	}

	reply, err := conn.RequestName(t.busName, dbus.NameFlagDoNotQueue)
	if err != nil {
		t.Close()
		return nil, fmt.Errorf("request bus name %s: %w", t.busName, err)
	}
	if reply != dbus.RequestNameReplyPrimaryOwner {
		t.Close()
		return nil, fmt.Errorf("bus name %s is already owned (reply %v)", t.busName, reply)
	}

	if err := conn.Export(&sniItem{t}, sniPath, sniIface); err != nil {
		t.Close()
		return nil, fmt.Errorf("export %s: %w", sniIface, err)
	}
	if err := conn.Export(&menuService{t}, menuPath, menuIface); err != nil {
		t.Close()
		return nil, fmt.Errorf("export %s: %w", menuIface, err)
	}

	t.props, err = prop.Export(conn, sniPath, prop.Map{
		sniIface: {
			"Category":      {Value: "ApplicationStatus", Emit: prop.EmitConst},
			"Id":            {Value: "devstats-tracker", Emit: prop.EmitConst},
			"Title":         {Value: "Devstats Tracker", Emit: prop.EmitTrue},
			"Status":        {Value: "Active", Emit: prop.EmitTrue},
			"WindowId":      {Value: int32(0), Emit: prop.EmitConst},
			"IconName":      {Value: "", Emit: prop.EmitTrue},
			"IconPixmap":    {Value: []Pixmap{}, Emit: prop.EmitTrue},
			"IconThemePath": {Value: "", Emit: prop.EmitConst},
			"Menu":          {Value: menuPath, Emit: prop.EmitConst},
			"ItemIsMenu":    {Value: false, Emit: prop.EmitConst},
			"ToolTip": {Value: ToolTip{
				Title:    "Devstats Tracker",
				Subtitle: "Loading contributions…",
			}, Emit: prop.EmitTrue},
		},
	})
	if err != nil {
		t.Close()
		return nil, fmt.Errorf("export item properties: %w", err)
	}

	t.menuProps, err = prop.Export(conn, menuPath, prop.Map{
		menuIface: {
			"Version":       {Value: uint32(3), Emit: prop.EmitConst},
			"TextDirection": {Value: "ltr", Emit: prop.EmitConst},
			"Status":        {Value: "normal", Emit: prop.EmitTrue},
			"IconThemePath": {Value: []string{}, Emit: prop.EmitConst},
		},
	})
	if err != nil {
		t.Close()
		return nil, fmt.Errorf("export menu properties: %w", err)
	}

	if err := conn.Export(introspect.NewIntrospectable(sniNode()), sniPath, "org.freedesktop.DBus.Introspectable"); err != nil {
		t.Close()
		return nil, fmt.Errorf("export item introspection: %w", err)
	}
	if err := conn.Export(introspect.NewIntrospectable(menuNode()), menuPath, "org.freedesktop.DBus.Introspectable"); err != nil {
		t.Close()
		return nil, fmt.Errorf("export menu introspection: %w", err)
	}

	watcher := conn.Object(watchIface, watchPath)
	if call := watcher.Call(watchIface+".RegisterStatusNotifierItem", 0, t.busName); call.Err != nil {
		t.Close()
		return nil, fmt.Errorf("register with %s: %w", watchIface, call.Err)
	}
	return t, nil
}

// Watch re-registers when the GNOME extension recreates its watcher (e.g. after
// a lock screen); items that don't re-register are dropped.
func (t *Tray) Watch(ctx context.Context) {
	match := []dbus.MatchOption{
		dbus.WithMatchInterface("org.freedesktop.DBus"),
		dbus.WithMatchMember("NameOwnerChanged"),
		dbus.WithMatchObjectPath(dbus.ObjectPath("/org/freedesktop/DBus")),
		dbus.WithMatchOption("arg0", watchIface),
	}
	if err := t.conn.AddMatchSignal(match...); err != nil {
		log.Printf("watch %s: add match: %v", watchIface, err)
	}
	defer func() {
		_ = t.conn.RemoveMatchSignal(match...)
	}()

	signals := make(chan *dbus.Signal, 16)
	t.conn.Signal(signals)
	defer t.conn.RemoveSignal(signals)

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case sig, ok := <-signals:
			if !ok {
				return
			}
			if sig.Name == "org.freedesktop.DBus.NameOwnerChanged" && len(sig.Body) >= 3 {
				if owner, _ := sig.Body[2].(string); owner != "" {
					t.ensureRegistered()
				}
			}
		case <-ticker.C:
			t.ensureRegistered()
		}
	}
}

func (t *Tray) ensureRegistered() {
	var variant dbus.Variant
	err := t.conn.Object(watchIface, watchPath).
		Call("org.freedesktop.DBus.Properties.Get", 0, watchIface, "RegisteredStatusNotifierItems").
		Store(&variant)
	if err != nil {
		return // watcher is gone; NameOwnerChanged will wake us when it returns
	}
	items, ok := variant.Value().([]string)
	if !ok {
		return
	}
	for _, item := range items {
		if item == t.busName {
			return
		}
	}
	if err := t.register(); err != nil {
		log.Printf("re-register with %s: %v", watchIface, err)
		return
	}
	log.Printf("re-registered tray icon with %s", watchIface)
}

func (t *Tray) register() error {
	return t.conn.Object(watchIface, watchPath).
		Call(watchIface+".RegisterStatusNotifierItem", 0, t.busName).Err
}

func (t *Tray) Close() {
	t.closeOnce.Do(func() {
		if t.conn == nil {
			return
		}
		if t.busName != "" {
			_, _ = t.conn.ReleaseName(t.busName)
		}
		_ = t.conn.Close()
	})
}

func (t *Tray) SetResult(res Result, thresholds []Threshold) {
	t.clearMissing()
	subtitle := fmt.Sprintf("%d in %s on %s (UTC)", res.Total, res.RepoGlob, res.Day)
	if n := len(res.Warnings); n > 0 {
		subtitle += fmt.Sprintf(" — %d warning(s)", n)
	}
	t.setStatus(
		renderBadgePixmaps(res.Total, thresholds),
		fmt.Sprintf("GitHub contributions: %d", res.Total),
		subtitle,
		fmt.Sprintf("%d contributions — %s — refreshed %s", res.Total, res.RepoGlob, time.Now().Format("15:04")),
	)
}

func (t *Tray) SetError(err error) {
	t.clearMissing()
	t.setStatus(
		renderErrorPixmaps(),
		"GitHub contributions: refresh failed",
		truncate(err.Error(), 160),
		"Refresh failed — "+truncate(err.Error(), 80),
	)
}

func (t *Tray) SetMissing(msg string) {
	t.mu.Lock()
	t.missing = true
	t.missingMsg = msg
	t.links = nil
	t.mu.Unlock()
	t.setStatus(
		renderMissingPixmaps(),
		"Config missing",
		truncate(msg, 200),
		"Config missing — "+truncate(msg, 100),
	)
}

func (t *Tray) clearMissing() {
	t.mu.Lock()
	t.missing = false
	t.missingMsg = ""
	t.mu.Unlock()
}

func (t *Tray) missingInfo() (bool, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.missing, t.missingMsg
}

func (t *Tray) SetLinks(links []Link) {
	t.mu.Lock()
	t.links = append([]Link(nil), links...)
	t.mu.Unlock()
	t.bumpMenu()
}

func (t *Tray) linkSnapshot() []Link {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]Link(nil), t.links...)
}

func (t *Tray) setStatus(pixmaps []Pixmap, title, subtitle, info string) {
	t.mu.Lock()
	t.info = info
	t.mu.Unlock()

	// SetMust: peers can only read these properties.
	t.props.SetMust(sniIface, "IconPixmap", pixmaps)
	t.props.SetMust(sniIface, "Title", title)
	t.props.SetMust(sniIface, "ToolTip", ToolTip{Title: title, Subtitle: subtitle})

	t.emit(sniIface + ".NewIcon")
	t.emit(sniIface + ".NewTitle")
	t.emit(sniIface + ".NewToolTip")
	t.bumpMenu()
}

func (t *Tray) emit(signal string) {
	if err := t.conn.Emit(sniPath, signal); err != nil {
		log.Printf("emit %s: %v", signal, err)
	}
}

func (t *Tray) bumpMenu() {
	t.mu.Lock()
	t.revision++
	rev := t.revision
	t.mu.Unlock()
	if err := t.conn.Emit(menuPath, menuIface+".LayoutUpdated", rev, menuRoot); err != nil {
		log.Printf("emit LayoutUpdated: %v", err)
	}
}

func (t *Tray) triggerRefresh() {
	if t.onRefresh != nil {
		go t.onRefresh()
	}
}

func (t *Tray) triggerQuit() {
	if t.onQuit != nil {
		go t.onQuit()
	}
}

type sniItem struct{ tray *Tray }

func (s *sniItem) Activate(x, y int32) *dbus.Error {
	if missing, msg := s.tray.missingInfo(); missing {
		notify("Config missing", msg)
	}
	s.tray.triggerRefresh()
	return nil
}

func (s *sniItem) SecondaryActivate(x, y int32) *dbus.Error { return nil }

func (s *sniItem) ContextMenu(x, y int32) *dbus.Error { return nil }

func (s *sniItem) Scroll(delta int32, orientation string) *dbus.Error { return nil }

type menuService struct{ tray *Tray }

func (m *menuService) GetLayout(parentID, recursionDepth int32, propertyNames []string) (uint32, menuLayout, *dbus.Error) {
	t := m.tray
	t.mu.Lock()
	rev := t.revision
	t.mu.Unlock()

	if parentID != menuRoot {
		props, ok := m.propsFor(parentID)
		if !ok {
			props = map[string]dbus.Variant{}
		}
		return rev, menuLayout{ID: parentID, Props: props}, nil
	}

	ids := m.itemIDs()
	children := make([]dbus.Variant, 0, len(ids))
	for _, id := range ids {
		props, _ := m.propsFor(id)
		children = append(children, dbus.MakeVariant(menuLayout{ID: id, Props: props}))
	}
	return rev, menuLayout{
		ID:       menuRoot,
		Props:    map[string]dbus.Variant{"children-display": dbus.MakeVariant("submenu")},
		Children: children,
	}, nil
}

func (m *menuService) itemIDs() []int32 {
	links := m.tray.linkSnapshot()
	ids := make([]int32, 0, len(links)+5)
	ids = append(ids, menuInfo)
	for i := range links {
		ids = append(ids, menuLinkBase+int32(i))
	}
	if len(links) > 0 {
		ids = append(ids, menuSeparator)
	}
	return append(ids, menuRefresh, menuQuit)
}

func (m *menuService) GetGroupProperties(ids []int32, propertyNames []string) ([]menuItemProps, *dbus.Error) {
	if len(ids) == 0 {
		ids = append([]int32{menuRoot}, m.itemIDs()...)
	}
	out := make([]menuItemProps, 0, len(ids))
	for _, id := range ids {
		if props, ok := m.propsFor(id); ok {
			out = append(out, menuItemProps{ID: id, Props: props})
		}
	}
	return out, nil
}

func (m *menuService) GetProperty(id int32, name string) (dbus.Variant, *dbus.Error) {
	props, ok := m.propsFor(id)
	if !ok {
		return dbus.Variant{}, dbus.NewError("com.canonical.dbusmenu.Error.UnknownId", nil)
	}
	v, ok := props[name]
	if !ok {
		return dbus.Variant{}, dbus.NewError("com.canonical.dbusmenu.Error.UnknownProperty", nil)
	}
	return v, nil
}

func (m *menuService) Event(id int32, eventID string, data dbus.Variant, timestamp uint32) *dbus.Error {
	if eventID != "clicked" {
		return nil
	}
	if id >= menuLinkBase {
		if link, ok := m.tray.linkForID(id); ok {
			openURL(link.URL) // already asynchronous
		}
		return nil
	}
	switch id {
	case menuRefresh:
		m.tray.triggerRefresh()
	case menuQuit:
		m.tray.triggerQuit()
	}
	return nil
}

func (m *menuService) EventGroup(events []menuEvent) ([]int32, *dbus.Error) {
	failed := []int32{}
	for _, e := range events {
		if err := m.Event(e.ID, e.EventID, e.Data, e.Timestamp); err != nil {
			failed = append(failed, e.ID)
		}
	}
	return failed, nil
}

func (m *menuService) AboutToShow(id int32) (bool, *dbus.Error) { return false, nil }

func (m *menuService) AboutToShowGroup(ids []int32) ([]int32, []int32, *dbus.Error) {
	return []int32{}, []int32{}, nil
}

func enabledItemProps(label string) map[string]dbus.Variant {
	return map[string]dbus.Variant{
		"label":   dbus.MakeVariant(label),
		"enabled": dbus.MakeVariant(true),
		"visible": dbus.MakeVariant(true),
	}
}

func (m *menuService) propsFor(id int32) (map[string]dbus.Variant, bool) {
	t := m.tray
	if id >= menuLinkBase {
		link, ok := t.linkForID(id)
		if !ok {
			return nil, false
		}
		return enabledItemProps(link.Label), true
	}
	switch id {
	case menuRoot:
		return map[string]dbus.Variant{"children-display": dbus.MakeVariant("submenu")}, true
	case menuInfo:
		t.mu.Lock()
		info := t.info
		t.mu.Unlock()
		return map[string]dbus.Variant{
			"label":   dbus.MakeVariant(info),
			"enabled": dbus.MakeVariant(false),
			"visible": dbus.MakeVariant(true),
		}, true
	case menuSeparator:
		return map[string]dbus.Variant{
			"type":    dbus.MakeVariant("separator"),
			"visible": dbus.MakeVariant(true),
		}, true
	case menuRefresh:
		return enabledItemProps("Refresh now"), true
	case menuQuit:
		return enabledItemProps("Quit"), true
	}
	return nil, false
}

func (t *Tray) linkForID(id int32) (Link, bool) {
	links := t.linkSnapshot()
	idx := int(id - menuLinkBase)
	if idx < 0 || idx >= len(links) {
		return Link{}, false
	}
	return links[idx], true
}

// Run (not Start) reaps the child; Start would leave a zombie per call.
func notify(summary, body string) {
	go func() {
		if err := exec.Command("notify-send", "-a", "devstats-tracker", summary, body).Run(); err != nil {
			log.Printf("%s: %s (%v)", summary, body, err)
		}
	}()
}

// Background; Run reaps the child.
func openURL(rawURL string) {
	go func() {
		if err := exec.Command("xdg-open", rawURL).Run(); err != nil {
			log.Printf("open %s: %v", rawURL, err)
		}
	}()
}

func truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// The GNOME extension finds items by scanning for this interface; without the
// XML the icon doesn't come back after an extension reload.
func sniNode() *introspect.Node {
	xy := func(name string) introspect.Method {
		return introspect.Method{
			Name: name,
			Args: []introspect.Arg{
				{Name: "x", Type: "i", Direction: "in"},
				{Name: "y", Type: "i", Direction: "in"},
			},
		}
	}
	return &introspect.Node{
		Name: string(sniPath),
		Interfaces: []introspect.Interface{
			prop.IntrospectData,
			{
				Name: sniIface,
				Methods: []introspect.Method{
					xy("Activate"),
					xy("SecondaryActivate"),
					xy("ContextMenu"),
					{Name: "Scroll", Args: []introspect.Arg{
						{Name: "delta", Type: "i", Direction: "in"},
						{Name: "orientation", Type: "s", Direction: "in"},
					}},
				},
				Signals: []introspect.Signal{
					{Name: "NewIcon"},
					{Name: "NewTitle"},
					{Name: "NewToolTip"},
					{Name: "NewStatus", Args: []introspect.Arg{
						{Name: "status", Type: "s", Direction: "out"},
					}},
				},
				Properties: []introspect.Property{
					{Name: "Category", Type: "s", Access: "read"},
					{Name: "Id", Type: "s", Access: "read"},
					{Name: "Title", Type: "s", Access: "read"},
					{Name: "Status", Type: "s", Access: "read"},
					{Name: "WindowId", Type: "i", Access: "read"},
					{Name: "IconName", Type: "s", Access: "read"},
					{Name: "IconPixmap", Type: "a(iiay)", Access: "read"},
					{Name: "IconThemePath", Type: "s", Access: "read"},
					{Name: "Menu", Type: "o", Access: "read"},
					{Name: "ItemIsMenu", Type: "b", Access: "read"},
					{Name: "ToolTip", Type: "(sa(iiay)ss)", Access: "read"},
				},
			},
		},
	}
}

func menuNode() *introspect.Node {
	return &introspect.Node{
		Name: string(menuPath),
		Interfaces: []introspect.Interface{
			prop.IntrospectData,
			{
				Name: menuIface,
				Methods: []introspect.Method{
					{Name: "GetLayout", Args: []introspect.Arg{
						{Name: "parentId", Type: "i", Direction: "in"},
						{Name: "recursionDepth", Type: "i", Direction: "in"},
						{Name: "propertyNames", Type: "as", Direction: "in"},
						{Name: "revision", Type: "u", Direction: "out"},
						{Name: "layout", Type: "(ia{sv}av)", Direction: "out"},
					}},
					{Name: "GetGroupProperties", Args: []introspect.Arg{
						{Name: "ids", Type: "ai", Direction: "in"},
						{Name: "propertyNames", Type: "as", Direction: "in"},
						{Name: "properties", Type: "a(ia{sv})", Direction: "out"},
					}},
					{Name: "GetProperty", Args: []introspect.Arg{
						{Name: "id", Type: "i", Direction: "in"},
						{Name: "name", Type: "s", Direction: "in"},
						{Name: "value", Type: "v", Direction: "out"},
					}},
					{Name: "Event", Args: []introspect.Arg{
						{Name: "id", Type: "i", Direction: "in"},
						{Name: "eventId", Type: "s", Direction: "in"},
						{Name: "data", Type: "v", Direction: "in"},
						{Name: "timestamp", Type: "u", Direction: "in"},
					}},
					{Name: "EventGroup", Args: []introspect.Arg{
						{Name: "events", Type: "a(isvu)", Direction: "in"},
						{Name: "idErrors", Type: "ai", Direction: "out"},
					}},
					{Name: "AboutToShow", Args: []introspect.Arg{
						{Name: "id", Type: "i", Direction: "in"},
						{Name: "needUpdate", Type: "b", Direction: "out"},
					}},
					{Name: "AboutToShowGroup", Args: []introspect.Arg{
						{Name: "ids", Type: "ai", Direction: "in"},
						{Name: "updatesNeeded", Type: "ai", Direction: "out"},
						{Name: "idErrors", Type: "ai", Direction: "out"},
					}},
				},
				Signals: []introspect.Signal{
					{Name: "LayoutUpdated", Args: []introspect.Arg{
						{Name: "revision", Type: "u", Direction: "out"},
						{Name: "parent", Type: "i", Direction: "out"},
					}},
					{Name: "ItemsPropertiesUpdated", Args: []introspect.Arg{
						{Name: "updatedProps", Type: "a(ia{sv})", Direction: "out"},
						{Name: "removedProps", Type: "a(ias)", Direction: "out"},
					}},
					{Name: "ItemActivationRequested", Args: []introspect.Arg{
						{Name: "id", Type: "i", Direction: "out"},
						{Name: "timestamp", Type: "u", Direction: "out"},
					}},
				},
				Properties: []introspect.Property{
					{Name: "Version", Type: "u", Access: "read"},
					{Name: "TextDirection", Type: "s", Access: "read"},
					{Name: "Status", Type: "s", Access: "read"},
					{Name: "IconThemePath", Type: "as", Access: "read"},
				},
			},
		},
	}
}
