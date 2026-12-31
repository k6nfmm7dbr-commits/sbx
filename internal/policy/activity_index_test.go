package policy

import (
	"reflect"
	"testing"

	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
)

func TestActivityPortIndexInvalidatesWhenNodesSliceReplaced(t *testing.T) {
	s := &Service{}
	first := []nodes.Node{{"id": 1, "type": "vless", "port": 443}}
	idx1 := s.activityPortIndex(first)
	if idx1[443] != "1" || idx1[8443] != "" {
		t.Fatalf("初始端口索引错误: %#v", idx1)
	}
	// 同一个不可变 slice 应复用同一索引 map。
	if reflect.ValueOf(s.activityPortIndex(first)).Pointer() != reflect.ValueOf(idx1).Pointer() {
		t.Fatal("节点未变时端口索引未复用")
	}
	second := []nodes.Node{{"id": 1, "type": "vless", "port": 8443}}
	idx2 := s.activityPortIndex(second)
	if idx2[443] != "" || idx2[8443] != "1" {
		t.Fatalf("节点替换后端口索引陈旧: %#v", idx2)
	}
}

func TestActivityIndexContentKey(t *testing.T) {
	s := &Service{}
	list := []nodes.Node{{"id": 1, "port": 443}}
	initial := s.activityPortIndex(list)
	same := s.activityPortIndex([]nodes.Node{{"id": 1, "port": 443}})
	if reflect.ValueOf(initial).Pointer() != reflect.ValueOf(same).Pointer() {
		t.Fatal("equal inventory missed cache")
	}
	list[0]["id"] = 2
	if got := s.activityPortIndex(list); got[443] != "2" {
		t.Fatalf("stale owner: %v", got)
	}
	list[0]["port"] = 8443
	if got := s.activityPortIndex(list); got[8443] != "2" || got[443] != "" {
		t.Fatalf("stale ports: %v", got)
	}
	if len(s.activityPortIndex(list[:0])) != 0 || len(s.activityPortIndex(nil)) != 0 || s.activityPortIndex(list)[8443] != "2" {
		t.Fatal("empty inventory invalidation")
	}
}
