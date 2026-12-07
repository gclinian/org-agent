package storagetest

import (
	"testing"

	"github.com/gclinian/org-agent/internal/adapters/storage/demodata"
	"github.com/gclinian/org-agent/internal/domain"
	"github.com/gclinian/org-agent/internal/ports"
)

func employeeEqual(a, b domain.Employee) bool {
	return a.ID == b.ID && a.Name == b.Name && stringsEqual(a.Aliases, b.Aliases) && a.Role == b.Role &&
		a.Title == b.Title && a.Department == b.Department && a.Email == b.Email &&
		a.ManagerID == b.ManagerID && a.Active == b.Active
}

func employeeIDs(emps []domain.Employee) []string {
	ids := make([]string, len(emps))
	for i, e := range emps {
		ids[i] = e.ID
	}
	return ids
}

func findByIdentity(t *testing.T, b Backend, channel domain.ChannelType, external string) (string, error) {
	t.Helper()
	e, err := b.Employees.FindByIdentity(t.Context(), channel, external)
	if err != nil {
		return "", err
	}
	return e.ID, nil
}

func expectIdentities(t *testing.T, b Backend, employeeID string, want ...domain.Identity) {
	t.Helper()
	got, err := b.Employees.ListIdentities(t.Context(), employeeID)
	if err != nil {
		t.Fatalf("ListIdentities(%s): %v", employeeID, err)
	}
	if !sliceEqual(got, want, equal[domain.Identity]) {
		t.Fatalf("ListIdentities(%s) = %v, want %v", employeeID, got, want)
	}
}

func expectResolves(t *testing.T, b Backend, channel domain.ChannelType, external, wantID string) {
	t.Helper()
	id, err := findByIdentity(t, b, channel, external)
	if wantID == "" {
		expectErr(t, "FindByIdentity("+external+")", err, ports.ErrNotFound)
		return
	}
	if err != nil || id != wantID {
		t.Fatalf("FindByIdentity(%s, %s) = %q, %v; want %s", channel, external, id, err, wantID)
	}
}

func runEmployees(t *testing.T, factory Factory) {
	t.Run("Get", func(t *testing.T) {
		b := factory(t)
		for _, want := range demodata.Employees() {
			got, err := b.Employees.Get(t.Context(), want.ID)
			if err != nil {
				t.Fatalf("Get(%s): %v", want.ID, err)
			}
			if !employeeEqual(want, *got) {
				t.Errorf("Get(%s) = %+v, want %+v", want.ID, *got, want)
			}
		}
		_, err := b.Employees.Get(t.Context(), "emp-nobody")
		expectErr(t, "Get(missing)", err, ports.ErrNotFound)
	})

	t.Run("FindByIdentity", func(t *testing.T) {
		b := factory(t)
		for _, id := range demodata.MockIdentities() {
			expectResolves(t, b, domain.ChannelMock, id.ExternalUserID, id.EmployeeID)
		}
		expectResolves(t, b, domain.ChannelMock, "mock-nobody", "")
		// The same external ID on another channel is a different account.
		expectResolves(t, b, domain.ChannelLINE, demodata.MockXiaoming, "")
	})

	t.Run("FindByIdentityInactive", func(t *testing.T) {
		b := factory(t)
		if b.SetEmployeeActive == nil {
			t.Skip("backend cannot deactivate employees")
		}
		if err := b.SetEmployeeActive(t.Context(), demodata.EmpXiaohua, false); err != nil {
			t.Fatalf("deactivate: %v", err)
		}
		expectResolves(t, b, domain.ChannelMock, demodata.MockXiaohua, "")
		expectResolves(t, b, domain.ChannelMock, demodata.MockXiaoming, demodata.EmpXiaoming)
		if err := b.SetEmployeeActive(t.Context(), demodata.EmpXiaohua, true); err != nil {
			t.Fatalf("reactivate: %v", err)
		}
		expectResolves(t, b, domain.ChannelMock, demodata.MockXiaohua, demodata.EmpXiaohua)
	})

	t.Run("ListSubordinates", func(t *testing.T) {
		b := factory(t)
		cases := []struct {
			manager string
			want    []string // ordered by name (code point order)
		}{
			// 張美玲, 李志傑, 王小明, 陳小華
			{demodata.EmpBoss, []string{demodata.EmpMeiling, demodata.EmpAjie, demodata.EmpXiaoming, demodata.EmpXiaohua}},
			{demodata.EmpMeiling, []string{demodata.EmpAjie}},
			{demodata.EmpXiaoming, nil},
			{"emp-nobody", nil},
		}
		for _, c := range cases {
			got, err := b.Employees.ListSubordinates(t.Context(), c.manager)
			if err != nil {
				t.Fatalf("ListSubordinates(%s): %v", c.manager, err)
			}
			if ids := employeeIDs(got); !stringsEqual(ids, c.want) {
				t.Errorf("ListSubordinates(%s) = %v, want %v", c.manager, ids, c.want)
			}
		}
		got, _ := b.Employees.ListSubordinates(t.Context(), demodata.EmpMeiling)
		if len(got) == 1 && !employeeEqual(got[0], demodata.Employees()[4]) {
			t.Errorf("subordinate record = %+v", got[0])
		}
	})

	t.Run("ListSubordinatesActiveOnly", func(t *testing.T) {
		b := factory(t)
		if b.SetEmployeeActive == nil {
			t.Skip("backend cannot deactivate employees")
		}
		if err := b.SetEmployeeActive(t.Context(), demodata.EmpMeiling, false); err != nil {
			t.Fatalf("deactivate: %v", err)
		}
		// 張美玲 is gone, but her active report is still below the boss.
		got, err := b.Employees.ListSubordinates(t.Context(), demodata.EmpBoss)
		want := []string{demodata.EmpAjie, demodata.EmpXiaoming, demodata.EmpXiaohua}
		if err != nil || !stringsEqual(employeeIDs(got), want) {
			t.Fatalf("ListSubordinates(boss) = %v, %v; want %v", employeeIDs(got), err, want)
		}
		got, err = b.Employees.ListSubordinates(t.Context(), demodata.EmpMeiling)
		if err != nil || !stringsEqual(employeeIDs(got), []string{demodata.EmpAjie}) {
			t.Fatalf("ListSubordinates(meiling) = %v, %v", employeeIDs(got), err)
		}
	})

	t.Run("ListIdentities", func(t *testing.T) {
		b := factory(t)
		for _, id := range demodata.MockIdentities() {
			expectIdentities(t, b, id.EmployeeID, id)
		}
		expectIdentities(t, b, "emp-nobody")
	})

	t.Run("BindIdentity", func(t *testing.T) {
		b := factory(t)
		ctx := t.Context()
		mockMing := domain.Identity{EmployeeID: demodata.EmpXiaoming, Channel: domain.ChannelMock, ExternalUserID: demodata.MockXiaoming}
		lineMing := domain.Identity{EmployeeID: demodata.EmpXiaoming, Channel: domain.ChannelLINE, ExternalUserID: "U-line-1"}

		// A new binding on another channel is added after the existing one.
		if err := b.Employees.BindIdentity(ctx, lineMing); err != nil {
			t.Fatalf("bind new: %v", err)
		}
		expectIdentities(t, b, demodata.EmpXiaoming, mockMing, lineMing)
		expectResolves(t, b, domain.ChannelLINE, "U-line-1", demodata.EmpXiaoming)

		// Binding the same identity again changes nothing.
		if err := b.Employees.BindIdentity(ctx, lineMing); err != nil {
			t.Fatalf("rebind: %v", err)
		}
		expectIdentities(t, b, demodata.EmpXiaoming, mockMing, lineMing)

		// A new account on the same channel replaces the old one.
		lineMing2 := domain.Identity{EmployeeID: demodata.EmpXiaoming, Channel: domain.ChannelLINE, ExternalUserID: "U-line-2"}
		if err := b.Employees.BindIdentity(ctx, lineMing2); err != nil {
			t.Fatalf("bind replacement: %v", err)
		}
		expectIdentities(t, b, demodata.EmpXiaoming, mockMing, lineMing2)
		expectResolves(t, b, domain.ChannelLINE, "U-line-1", "")
		expectResolves(t, b, domain.ChannelLINE, "U-line-2", demodata.EmpXiaoming)

		// Another employee takes the account over.
		lineHua := domain.Identity{EmployeeID: demodata.EmpXiaohua, Channel: domain.ChannelLINE, ExternalUserID: "U-line-2"}
		if err := b.Employees.BindIdentity(ctx, lineHua); err != nil {
			t.Fatalf("bind takeover: %v", err)
		}
		expectResolves(t, b, domain.ChannelLINE, "U-line-2", demodata.EmpXiaohua)
		expectIdentities(t, b, demodata.EmpXiaoming, mockMing)
		expectIdentities(t, b, demodata.EmpXiaohua,
			domain.Identity{EmployeeID: demodata.EmpXiaohua, Channel: domain.ChannelMock, ExternalUserID: demodata.MockXiaohua}, lineHua)

		// Taking over an account also replaces the taker's own account on
		// that channel.
		mockAjie := domain.Identity{EmployeeID: demodata.EmpAjie, Channel: domain.ChannelMock, ExternalUserID: demodata.MockXiaoming}
		if err := b.Employees.BindIdentity(ctx, mockAjie); err != nil {
			t.Fatalf("bind takeover on mock: %v", err)
		}
		expectIdentities(t, b, demodata.EmpAjie, mockAjie)
		expectIdentities(t, b, demodata.EmpXiaoming)
		expectResolves(t, b, domain.ChannelMock, demodata.MockXiaoming, demodata.EmpAjie)
		expectResolves(t, b, domain.ChannelMock, demodata.MockAjie, "")

		// Unknown employee: nothing changes.
		err := b.Employees.BindIdentity(ctx, domain.Identity{EmployeeID: "emp-nobody", Channel: domain.ChannelMock, ExternalUserID: demodata.MockBoss})
		expectErr(t, "BindIdentity(unknown employee)", err, ports.ErrNotFound)
		expectResolves(t, b, domain.ChannelMock, demodata.MockBoss, demodata.EmpBoss)
	})
}

func runInbox(t *testing.T, factory Factory) {
	mark := func(t *testing.T, b Backend, ch domain.ChannelType, id string, want bool) {
		t.Helper()
		first, err := b.Inbox.MarkSeen(t.Context(), ch, id)
		if err != nil || first != want {
			t.Fatalf("MarkSeen(%s, %q) = %v, %v; want %v", ch, id, first, err, want)
		}
	}

	t.Run("FirstAndDuplicate", func(t *testing.T) {
		b := factory(t)
		mark(t, b, domain.ChannelLINE, "evt-1", true)
		mark(t, b, domain.ChannelLINE, "evt-1", false)
		mark(t, b, domain.ChannelLINE, "evt-1", false)
		mark(t, b, domain.ChannelLINE, "evt-2", true)
	})

	t.Run("EmptyIDAlwaysFirst", func(t *testing.T) {
		b := factory(t)
		mark(t, b, domain.ChannelLINE, "", true)
		mark(t, b, domain.ChannelLINE, "", true)
		if err := b.Inbox.Forget(t.Context(), domain.ChannelLINE, ""); err != nil {
			t.Fatalf("Forget(empty): %v", err)
		}
		mark(t, b, domain.ChannelLINE, "", true)
	})

	t.Run("ChannelIsolation", func(t *testing.T) {
		b := factory(t)
		mark(t, b, domain.ChannelLINE, "evt-1", true)
		mark(t, b, domain.ChannelSlack, "evt-1", true)
		mark(t, b, domain.ChannelMock, "evt-1", true)
		mark(t, b, domain.ChannelSlack, "evt-1", false)
		if err := b.Inbox.Forget(t.Context(), domain.ChannelSlack, "evt-1"); err != nil {
			t.Fatalf("Forget: %v", err)
		}
		mark(t, b, domain.ChannelLINE, "evt-1", false)
		mark(t, b, domain.ChannelSlack, "evt-1", true)
	})

	t.Run("Forget", func(t *testing.T) {
		b := factory(t)
		mark(t, b, domain.ChannelLINE, "evt-1", true)
		if err := b.Inbox.Forget(t.Context(), domain.ChannelLINE, "evt-1"); err != nil {
			t.Fatalf("Forget: %v", err)
		}
		mark(t, b, domain.ChannelLINE, "evt-1", true)
		mark(t, b, domain.ChannelLINE, "evt-1", false)
		if err := b.Inbox.Forget(t.Context(), domain.ChannelLINE, "evt-never-seen"); err != nil {
			t.Fatalf("Forget(unknown): %v", err)
		}
	})

	t.Run("Race", func(t *testing.T) {
		b := factory(t)
		var (
			firsts [raceWorkers]bool
			errs   [raceWorkers]error
		)
		race(raceWorkers, func(i int) {
			firsts[i], errs[i] = b.Inbox.MarkSeen(t.Context(), domain.ChannelLINE, "evt-race")
		})
		n := 0
		for i := range raceWorkers {
			if errs[i] != nil {
				t.Fatalf("worker %d: %v", i, errs[i])
			}
			if firsts[i] {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("%d workers saw the event first, want exactly 1", n)
		}
	})
}
