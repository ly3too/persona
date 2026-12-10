import Foundation
import Testing
@testable import Persona
import PersonaWire

/// The composer's model menu is drawn in a view graph of its own and replaced only by one that is not equal to it
/// (`ComposerModesMenu`, #29052): a working agent's pushes, which change its session several times a second, must leave
/// it equal, and every change to what it draws must not.
@MainActor
struct ComposerModesMenuTests {
    private let key = SessionKey(group: "", machineID: "box", sessionID: "s1")

    private func session(_ extra: String = "") throws -> Session {
        try JSON.decoder.decode(Session.self, from: Data(
            #"{"machine_id":"box","session_id":"s1","status":"working","state":"working","pane_id":"p1","model":"opus","effort":"high","permission_mode":"acceptEdits"\#(extra)}"#.utf8))
    }

    private func menu(_ s: Session, shown: SessionModesMenu.Shown = .init()) -> SessionModesMenu {
        SessionModesMenu(key: key, session: s, picksModel: true, otherModel: {}, shown: shown)
    }

    @Test func aWorkingAgentsPushLeavesTheMenuEqual() throws {
        let before = try session(#","rev":1,"last_text":"Reading the tests","updated_at":"2026-12-01T08:00:00Z","activity":"Read","context_tokens":1000"#)
        let after = try session(#","rev":2,"last_text":"Running the tests","updated_at":"2026-12-01T08:00:02Z","activity":"Bash","context_tokens":4000,"pending_interactions":1"#)
        #expect(before != after)
        #expect(menu(before) == menu(after))
        #expect(ComposerModesMenu(title: .init(model: "Opus 5.5", effort: "High"), disclosure: false, items: menu(before))
            == ComposerModesMenu(title: .init(model: "Opus 5.5", effort: "High"), disclosure: false, items: menu(after)))
    }

    @Test func whatTheMenuDrawsMakesADifferentMenu() throws {
        let s = try session()
        func changed(_ change: (inout Session) -> Void) -> SessionModesMenu {
            var t = s
            change(&t)
            return menu(t)
        }
        #expect(menu(s) != changed { $0.effort = "max" }, "the effort ticked")
        #expect(menu(s) != changed { $0.model = "sonnet" }, "the model ticked")
        #expect(menu(s) != changed { $0.permissionMode = "plan" }, "the permission mode")
        #expect(menu(s) != changed { $0.pendingEffort = "low" }, "an effort change waiting for the turn")
        #expect(menu(s) != changed { $0.ultracode = true }, "ultracode")
        #expect(menu(s) != changed { $0.state = .idle }, "models can be switched once it stops")
        let models = [AgentModel(id: "opus", name: "Opus 5.5")]
        #expect(menu(s) != menu(s, shown: .init(models: models)), "the launcher's list was read")
        #expect(menu(s) != menu(s, shown: .init(changingSpeed: true)))
        #expect(menu(s) != menu(s, shown: .init(keepsEffort: true)))
        #expect(menu(s) != SessionModesMenu(key: key, session: s, picksModel: true, shown: .init()), "Other Model… comes and goes")
    }

    @Test func theButtonsWordsMakeADifferentMenu() throws {
        let items = menu(try session())
        let opus = ComposerModesMenu(title: .init(model: "Opus 5.5", effort: "High"), disclosure: false, items: items)
        #expect(opus != ComposerModesMenu(title: .init(model: "Opus 5.5", effort: "Max"), disclosure: false, items: items))
        #expect(opus != ComposerModesMenu(title: .init(model: "Opus 5.5", effort: "High"), disclosure: true, items: items))
    }
}
